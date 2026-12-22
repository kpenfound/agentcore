// Offline probe for Linux perf task records. The only measured process is a
// child that execs this fixture. The probe never runs an agent.
#define _GNU_SOURCE
#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <linux/landlock.h>
#include <linux/perf_event.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/syscall.h>
#include <sys/timerfd.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

enum { millisecond = 1000000, unsupported = 77 };

static void require(int ok, const char *operation)
{
	if (!ok) {
		perror(operation);
		exit(1);
	}
}

static uint64_t realtime(void)
{
	struct timespec now;
	require(clock_gettime(CLOCK_REALTIME, &now) == 0, "clock_gettime");
	return (uint64_t)now.tv_sec * 1000000000 + now.tv_nsec;
}

static void delay_observation(void)
{
	struct timespec delay = { .tv_nsec = 200 * millisecond };
	require(nanosleep(&delay, NULL) == 0, "nanosleep");
}

static void confine(const char *path)
{
	struct landlock_ruleset_attr rules = {
		.handled_access_fs = LANDLOCK_ACCESS_FS_EXECUTE |
				     LANDLOCK_ACCESS_FS_READ_FILE |
				     LANDLOCK_ACCESS_FS_WRITE_FILE,
	};
	int fd = syscall(SYS_landlock_create_ruleset, &rules, sizeof(rules), 0);
	require(fd >= 0, "landlock_create_ruleset");
	int executable = open(path, O_PATH | O_CLOEXEC);
	require(executable >= 0, "open fixture");
	struct landlock_path_beneath_attr allow = {
		.parent_fd = executable,
		.allowed_access = LANDLOCK_ACCESS_FS_EXECUTE | LANDLOCK_ACCESS_FS_READ_FILE,
	};
	require(syscall(SYS_landlock_add_rule, fd, LANDLOCK_RULE_PATH_BENEATH, &allow, 0) == 0,
		"landlock_add_rule");
	require(prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) == 0, "no_new_privs");
	require(syscall(SYS_landlock_restrict_self, fd, 0) == 0, "landlock_restrict_self");
	close(executable);
	close(fd);

	int outside = open("/proc/self/status", O_RDONLY | O_CLOEXEC);
	assert(outside < 0 && errno == EACCES);
}

struct fixture {
	int gate;
	int marker;
};

struct tool_mark {
	uint64_t time;
	uint32_t tid;
};

// Release the last thread only after the observer has seen the leader exit.
static void *last_thread(void *arg)
{
	struct fixture *fixture = arg;
	char byte;
	require(read(fixture->gate, &byte, 1) == 1, "read thread gate");
	struct tool_mark mark = { realtime(), syscall(SYS_gettid) };
	require(write(fixture->marker, &mark, sizeof(mark)) == sizeof(mark), "write tool marker");
	return NULL;
}

static void workload(const char *scenario, int gate, int marker)
{
	if (!strcmp(scenario, "overflow")) {
		for (int i = 0; i < 4096; i++)
			require(prctl(PR_SET_NAME, "clock-fixture") == 0, "rename fixture");
		_exit(0);
	}
	uint64_t entered = realtime();
	require(write(marker, &entered, sizeof(entered)) == sizeof(entered), "write CLI entry marker");
	pid_t descendant = fork();
	require(descendant >= 0, "fork descendant");
	if (descendant == 0)
		_exit(0);
	require(waitpid(descendant, NULL, 0) == descendant, "wait descendant");

	static struct fixture fixture;
	fixture = (struct fixture){ gate, marker };
	pthread_t thread;
	require(pthread_create(&thread, NULL, last_thread, &fixture) == 0, "pthread_create");
	syscall(SYS_exit, 0);
	abort();
}

static int perf_open(pid_t child, int tracking)
{
	struct perf_event_attr attr = {
		.size = sizeof(attr),
		.type = PERF_TYPE_SOFTWARE,
		.config = PERF_COUNT_SW_DUMMY,
		.exclude_kernel = 1,
		.exclude_hv = 1,
		.use_clockid = 1,
		.clockid = CLOCK_REALTIME,
		.sample_type = PERF_SAMPLE_TIME,
		.sample_id_all = 1,
		.task = tracking,
		.comm = tracking,
		.comm_exec = tracking,
		.inherit = tracking,
		.inherit_thread = tracking,
	};
	return syscall(SYS_perf_event_open, &attr, child, -1, -1, PERF_FLAG_FD_CLOEXEC);
}

struct task_record {
	struct perf_event_header header;
	uint32_t pid, ppid, tid, ptid;
	uint64_t time, sample_time;
};

struct observations {
	uint64_t exec, leader_exit, thread_exit;
	uint32_t thread;
	unsigned execs, forks, exits;
	int loss;
};

static struct observations observe(struct perf_event_mmap_page *ring, pid_t child)
{
	struct observations result = {0};
	uint64_t head = __atomic_load_n(&ring->data_head, __ATOMIC_ACQUIRE);
	const char *data = (const char *)ring + ring->data_offset;

	// Leave data_tail at zero for this short probe. A terminal drop need
	// not have space for a LOST record. Reject a nearly full buffer too.
	if (head >= ring->data_size || ring->data_size - head <= 256) {
		result.loss = 1;
		return result;
	}

	for (uint64_t position = 0; position < head;) {
		struct perf_event_header header;
		require(head - position >= sizeof(header), "truncated header");
		memcpy(&header, data + position, sizeof(header));
		require(header.size >= sizeof(header) && header.size <= head - position,
			"invalid perf record size");
		if (header.type == PERF_RECORD_COMM && (header.misc & PERF_RECORD_MISC_COMM_EXEC)) {
			uint32_t ids[2];
			require(header.size >= 32, "invalid COMM_EXEC record");
			memcpy(ids, data + position + sizeof(header), sizeof(ids));
			require(ids[0] == (uint32_t)child && ids[1] == (uint32_t)child, "foreign COMM_EXEC");
			memcpy(&result.exec, data + position + header.size - sizeof(result.exec),
			       sizeof(result.exec));
			result.execs++;
		}
		if (header.type == PERF_RECORD_FORK || header.type == PERF_RECORD_EXIT) {
			struct task_record task;
			require(header.size == sizeof(task), "invalid task record");
			memcpy(&task, data + position, sizeof(task));
			require(task.sample_time <= task.time && task.time - task.sample_time < 1000 * millisecond,
				"task record timestamps disagree");
			if (header.type == PERF_RECORD_FORK && task.pid == (uint32_t)child)
				result.forks++;
			if (header.type == PERF_RECORD_EXIT) {
				require(task.pid == (uint32_t)child, "foreign EXIT");
				result.exits++;
				if (task.tid == (uint32_t)child) {
					result.leader_exit = task.time;
				} else {
					result.thread = task.tid;
					result.thread_exit = task.time;
				}
			}
		}
		if (header.type == PERF_RECORD_LOST || header.type == PERF_RECORD_LOST_SAMPLES)
			result.loss = 1;
		position += header.size;
	}
	return result;
}

static int stable_clock(void)
{
	int fd = timerfd_create(CLOCK_REALTIME, TFD_CLOEXEC | TFD_NONBLOCK);
	require(fd >= 0, "timerfd_create");
	struct itimerspec timer = { .it_value.tv_sec = realtime() / 1000000000 + 60 };
	require(timerfd_settime(fd, TFD_TIMER_ABSTIME | TFD_TIMER_CANCEL_ON_SET, &timer, NULL) == 0,
		"timerfd_settime");
	return fd;
}

static void check_clock_change(void)
{
	int timer = stable_clock();
	puts("clock timer armed");
	fflush(stdout);
	struct pollfd wait = { .fd = timer, .events = POLLIN };
	require(poll(&wait, 1, 5000) == 1, "wait for test VM clock change");
	uint64_t ticks;
	require(read(timer, &ticks, sizeof(ticks)) == -1 && errno == ECANCELED,
		"clock change should invalidate timestamps");
	close(timer);
	puts("discontinuous clock: observation rejected");
}

static int check(const char *self, const char *scenario)
{
	int gate[2], status_pipe[2], marks[2];
	require(pipe(gate) == 0 && pipe2(status_pipe, O_CLOEXEC) == 0 && pipe(marks) == 0, "pipe");
	pid_t child = fork();
	require(child >= 0, "fork CLI");
	if (child == 0) {
		require(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0, "parent death signal");
		close(gate[1]);
		close(status_pipe[0]);
		close(marks[0]);
		char byte, gate_arg[16], mark_arg[16];
		if (read(gate[0], &byte, 1) != 1)
			_exit(125);
		snprintf(gate_arg, sizeof(gate_arg), "%d", gate[0]);
		snprintf(mark_arg, sizeof(mark_arg), "%d", marks[1]);
		const char *target = !strcmp(scenario, "failed") ? "/nonexistent-clock-fixture" : self;
		execl(target, target, "--child", scenario, gate_arg, mark_arg, NULL);
		int error = errno;
		if (write(status_pipe[1], &error, sizeof(error)) != sizeof(error))
			_exit(125);
		_exit(127);
	}
	close(gate[0]);
	close(status_pipe[1]);
	close(marks[1]);

	int sink = perf_open(child, 0);
	int tracker = sink < 0 ? -1 : perf_open(child, 1);
	long page_size = sysconf(_SC_PAGESIZE);
	require(page_size > 0, "page size");
	size_t size = page_size * 2;
	struct perf_event_mmap_page *ring = tracker < 0 ? MAP_FAILED :
		mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, sink, 0);
	if (ring == MAP_FAILED || ioctl(tracker, PERF_EVENT_IOC_SET_OUTPUT, sink) < 0) {
		const char *setup = sink < 0 ? "perf_event_open sink" : tracker < 0 ? "perf_event_open tracker" :
			ring == MAP_FAILED ? "perf mmap sink" : "PERF_EVENT_IOC_SET_OUTPUT";
		fprintf(stderr, "unsupported: %s: %s\n", setup, strerror(errno));
		close(gate[1]);
		waitpid(child, NULL, 0);
		return unsupported;
	}

	int timer = stable_clock();
	uint64_t release = realtime();
	require(write(gate[1], "x", 1) == 1, "release CLI");
	int exec_error = 0;
	ssize_t exec_status = read(status_pipe[0], &exec_error, sizeof(exec_error));
	uint64_t entered = 0;
	if (!strcmp(scenario, "threaded")) {
		require(exec_status == 0, "CLI exec");
		require(read(marks[0], &entered, sizeof(entered)) == sizeof(entered), "read CLI entry marker");
		for (;;) {
			struct observations seen = observe(ring, child);
			require(!seen.loss && realtime() - release < 3000ULL * millisecond,
				"leader EXIT missing or lost");
			if (seen.leader_exit)
				break;
			struct timespec poll = { .tv_nsec = millisecond };
			nanosleep(&poll, NULL);
		}
		require(write(gate[1], "x", 1) == 1, "release last thread");
	}
	close(gate[1]);

	siginfo_t status;
	require(waitid(P_PID, child, &status, WEXITED | WNOWAIT) == 0, "waitid");
	uint64_t exit_observed = realtime();
	delay_observation();
	struct observations seen = observe(ring, child);
	uint64_t collected = realtime(), ticks;
	require(read(timer, &ticks, sizeof(ticks)) == -1 && errno == EAGAIN, "real-time clock changed");

	int wait_status;
	require(waitpid(child, &wait_status, 0) == child, "reap");
	assert(WIFEXITED(wait_status));
	if (!strcmp(scenario, "failed")) {
		// Landlock can reject a path with EACCES before lookup returns ENOENT.
		assert(exec_status == sizeof(exec_error));
		assert(exec_error == ENOENT || exec_error == EACCES);
		assert(WEXITSTATUS(wait_status) == 127 && !seen.loss && seen.execs == 0 && seen.exits == 1);
		puts("failed exec: exit recorded, no CLI launch");
	} else if (!strcmp(scenario, "overflow")) {
		assert(exec_status == 0 && WEXITSTATUS(wait_status) == 0 && seen.loss);
		puts("overflow: observation rejected even if the terminal LOST record could not fit");
	} else {
		struct tool_mark mark;
		require(read(marks[0], &mark, sizeof(mark)) == sizeof(mark), "read tool marker");
		assert(WEXITSTATUS(wait_status) == 0 && !seen.loss && seen.execs == 1);
		assert(seen.forks == 1 && seen.exits == 2 && seen.thread == mark.tid);
		assert(release <= seen.exec && seen.exec <= entered);
		assert(seen.exec <= seen.leader_exit && seen.leader_exit < mark.time);
		assert(mark.time <= seen.thread_exit && seen.thread_exit <= exit_observed);
		assert(collected - seen.thread_exit >= 150 * millisecond);
		printf("threaded: exec=%llu leader_exit=%llu last_thread_exit=%llu read_delay_ms=%.1f\n",
		       (unsigned long long)seen.exec, (unsigned long long)seen.leader_exit,
		       (unsigned long long)seen.thread_exit, (collected - seen.thread_exit) / 1e6);
	}
	close(marks[0]);
	close(status_pipe[0]);
	close(timer);
	munmap(ring, size);
	close(tracker);
	close(sink);
	return 0;
}

int main(int argc, char **argv)
{
	alarm(15);
	if (argc == 5 && !strcmp(argv[1], "--child"))
		workload(argv[2], atoi(argv[3]), atoi(argv[4]));
	if (argc == 2 && !strcmp(argv[1], "--clock-change")) {
		check_clock_change();
		return 0;
	}

	char *self = realpath(argv[0], NULL);
	require(self != NULL, "resolve fixture path");
	if (argc == 2 && !strcmp(argv[1], "--landlock"))
		confine(self);
	const char *scenarios[] = {"threaded", "failed", "overflow"};
	for (unsigned i = 0; i < sizeof(scenarios) / sizeof(scenarios[0]); i++) {
		int status = check(self, scenarios[i]);
		if (status)
			return status;
	}
	free(self);
	return 0;
}
