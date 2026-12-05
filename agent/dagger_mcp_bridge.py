import json
import os
import sys
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
endpoint = os.environ["TURN_ENDPOINT"]
headers = {
    "Authorization": "Bearer " + os.environ["TURN_TOKEN"],
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
}
limit = 8 << 20


def response_body(response):
    if response.headers.get_content_type() != "text/event-stream":
        return json.loads(response.read(limit))
    remaining = limit
    while remaining:
        line = response.readline(remaining)
        if not line:
            break
        remaining -= len(line)
        if line.startswith(b"data:"):
            return json.loads(line[5:])
    raise ValueError("missing MCP response")


for line in sys.stdin.buffer:
    msg = json.loads(line)
    try:
        req = urllib.request.Request(endpoint, data=line, headers=headers)
        with opener.open(req, timeout=60) as response:
            if sid := response.headers.get("MCP-Session-Id"):
                headers["Mcp-Session-Id"] = sid
            if "id" not in msg:
                continue
            reply = response_body(response)
            if msg["method"] == "initialize" and "result" in reply:
                headers["MCP-Protocol-Version"] = reply["result"]["protocolVersion"]
            print(json.dumps(reply), flush=True)
    except Exception:
        if "id" in msg:
            print(json.dumps({"jsonrpc": "2.0", "id": msg["id"], "error": {"code": -32000, "message": "MCP broker did not return a response"}}), flush=True)
