// Offline probe for Darwin's pre-reap process exit timestamp.
#define _DARWIN_C_SOURCE
#include <assert.h>
#include <errno.h>
#include <libproc.h>
#include <mach/host_notify.h>
#include <mach/mach.h>
#include <mach/mach_time.h>
#include <pthread.h>
#include <signal.h>
#include <spawn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

extern char **environ;

enum { millisecond = 1000000, unsupported = 77 };

static void require(int ok, const char *operation)
{
	if (!ok) {
		perror(operation);
		exit(1);
	}
}

static mach_timebase_info_data_t timebase;

static int64_t nanoseconds(uint64_t ticks)
{
	return (__uint128_t)ticks * timebase.numer / timebase.denom;
}

struct clock_sample {
	int64_t absolute_before, absolute_after, wall, continuous;
};

static struct clock_sample sample(void)
{
	struct timespec time;
	struct clock_sample current;
	current.absolute_before = nanoseconds(mach_absolute_time());
	require(clock_gettime(CLOCK_REALTIME, &time) == 0, "clock_gettime");
	current.continuous = nanoseconds(mach_continuous_time());
	current.absolute_after = nanoseconds(mach_absolute_time());
	current.wall = (int64_t)time.tv_sec * 1000000000 + time.tv_nsec;
	return current;
}

static int64_t midpoint(struct clock_sample s)
{
	return s.absolute_before + (s.absolute_after - s.absolute_before) / 2;
}

static int64_t conversion_uncertainty(struct clock_sample start, struct clock_sample end)
{
	int64_t uncertainty = start.absolute_after - start.absolute_before +
			      end.absolute_after - end.absolute_before;
	int64_t continuous_delta = (start.continuous - midpoint(start)) -
				   (end.continuous - midpoint(end));
	if (llabs(continuous_delta) > uncertainty)
		return millisecond;
	return uncertainty + llabs((start.wall - midpoint(start)) - (end.wall - midpoint(end)));
}

static void *short_thread(void *arg)
{
	return arg;
}

static void child(void)
{
	pthread_t thread;
	require(pthread_create(&thread, NULL, short_thread, NULL) == 0, "pthread_create");
	require(pthread_join(thread, NULL) == 0, "pthread_join");
	// stdout is the parent's private pipe. This mark follows thread exit.
	uint64_t last_user_code = mach_absolute_time();
	require(write(STDOUT_FILENO, &last_user_code, sizeof(last_user_code)) == sizeof(last_user_code),
		"write child marker");
}

static uint64_t exit_ticks(pid_t pid)
{
	struct rusage_info_v2 usage = {0};
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&usage) != 0) {
		perror("proc_pid_rusage");
		return 0;
	}
	return usage.ri_proc_exit_abstime;
}

int main(int argc, char **argv)
{
	if (argc == 2 && !strcmp(argv[1], "--child")) {
		child();
		return 0;
	}
	alarm(10);
	require(mach_timebase_info(&timebase) == KERN_SUCCESS && timebase.denom, "mach_timebase_info");
	char *path = realpath(argv[0], NULL);
	require(path != NULL, "resolve fixture path");

	pid_t pid;
	char *missing[] = { "/nonexistent-clock-fixture", NULL };
	int failed = posix_spawn(&pid, missing[0], NULL, NULL, missing, environ);
	assert(failed == ENOENT || failed == EACCES || failed == EPERM);
	puts("failed exec: no CLI launch");

	mach_port_t host = mach_host_self(), port;
	if (mach_port_allocate(mach_task_self(), MACH_PORT_RIGHT_RECEIVE, &port) != KERN_SUCCESS ||
	    host_request_notification(host, HOST_NOTIFY_CALENDAR_CHANGE, port) != KERN_SUCCESS) {
		fputs("unsupported: calendar change notification unavailable\n", stderr);
		return unsupported;
	}
	mach_port_deallocate(mach_task_self(), host);

	int channel[2];
	require(pipe(channel) == 0, "pipe");
	posix_spawn_file_actions_t actions;
	require(posix_spawn_file_actions_init(&actions) == 0, "init spawn actions");
	require(posix_spawn_file_actions_addclose(&actions, channel[0]) == 0, "spawn close reader");
	require(posix_spawn_file_actions_adddup2(&actions, channel[1], STDOUT_FILENO) == 0, "spawn dup writer");
	require(posix_spawn_file_actions_addclose(&actions, channel[1]) == 0, "spawn close writer");
	char *args[] = { path, "--child", NULL };
	struct clock_sample start = sample();
	int spawn_error = posix_spawn(&pid, path, &actions, NULL, args, environ);
	int64_t confirmed = nanoseconds(mach_absolute_time());
	require(spawn_error == 0, "spawn fixture");
	posix_spawn_file_actions_destroy(&actions);
	close(channel[1]);
	free(path);

	uint64_t last_user_code;
	require(read(channel[0], &last_user_code, sizeof(last_user_code)) == sizeof(last_user_code),
		"read child marker");
	close(channel[0]);
	siginfo_t status;
	require(waitid(P_PID, pid, &status, WEXITED | WNOWAIT) == 0, "waitid without reaping");
	uint64_t ready = mach_absolute_time();
	uint64_t first = exit_ticks(pid);
	struct timespec delay = { .tv_nsec = 200 * millisecond };
	require(nanosleep(&delay, NULL) == 0, "delay observation");
	uint64_t second = exit_ticks(pid);
	struct clock_sample end = sample();
	int wait_status;
	require(waitpid(pid, &wait_status, 0) == pid, "reap fixture");
	assert(WIFEXITED(wait_status) && WEXITSTATUS(wait_status) == 0);
	if (!first || !second) {
		fputs("unsupported: child exit timestamp unavailable before reap\n", stderr);
		return unsupported;
	}
	assert(first == second && last_user_code <= first && first <= ready);
	assert(end.absolute_before - nanoseconds(second) >= 150 * millisecond);

	struct clock_sample step = end, slept = end;
	step.wall += 5 * millisecond;
	slept.continuous += 5 * millisecond;
	assert(conversion_uncertainty(end, step) >= millisecond);
	assert(conversion_uncertainty(end, slept) >= millisecond);
	union {
		mach_msg_header_t header;
		char buffer[256];
	} notification;
	kern_return_t received = mach_msg(&notification.header, MACH_RCV_MSG | MACH_RCV_TIMEOUT,
					  0, sizeof(notification), port, 0, MACH_PORT_NULL);
	mach_port_destroy(mach_task_self(), port);
	int64_t uncertainty = conversion_uncertainty(start, end);
	if (received != MACH_RCV_TIMED_OUT || uncertainty >= millisecond) {
		fputs("unknown: calendar change, sleep or excessive clock conversion uncertainty\n", stderr);
		return unsupported;
	}

	int64_t offset = start.wall - midpoint(start);
	int64_t launch_window = confirmed - start.absolute_before;
	printf("exit_realtime_ns=%lld launch_window_ns=%lld read_delay_ms=%.1f\n",
	       (long long)(offset + nanoseconds(second)), (long long)launch_window,
	       (end.absolute_before - nanoseconds(second)) / 1e6);
	if (launch_window + uncertainty >= millisecond) {
		fputs("unknown launch: spawn and clock conversion uncertainty is at least 1ms\n", stderr);
		return unsupported;
	}
	return 0;
}
