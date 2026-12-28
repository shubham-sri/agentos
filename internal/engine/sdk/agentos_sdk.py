"""AgentOS for Python agents. Already importable inside every sandbox:

    from agentos_sdk import agent

    while True:
        message = agent.receive()
        agent.send_message_to_user("You said: " + message.text)

Any other language can use the same HTTP API at $AGENTOS_URL.
"""
import dataclasses
import json
import os
import time
import urllib.error
import urllib.parse
import urllib.request

__all__ = ["agent", "Agent", "AgentOSError", "Goal", "Message"]


class AgentOSError(Exception):
    """A request was refused. `status` is the HTTP status code."""

    def __init__(self, status, text):
        super().__init__(text)
        self.status = status


@dataclasses.dataclass(frozen=True)
class Message:
    id: int
    text: str
    sender: str  # "human" or the name of an agent
    is_human: bool  # decided by AgentOS; an agent cannot fake it
    kind: str  # "message", or "goal" when the human changed your goal
    priority: str
    sent_at: str


@dataclasses.dataclass(frozen=True)
class Goal:
    sandbox: str  # shared by every agent
    agent: str  # yours alone; may be empty
    version: int

    def __str__(self):
        return self.sandbox + (f"\nYour part: {self.agent}" if self.agent else "")


class Agent:
    def __init__(self, url=None):
        self._url = url or os.environ.get("AGENTOS_URL", "http://127.0.0.1:7070")
        self._open = urllib.request.build_opener(urllib.request.ProxyHandler({})).open

    def _call(self, method, path, body=None, timeout=30):
        request = urllib.request.Request(self._url + path, data=body, method=method)
        try:
            with self._open(request, timeout=timeout) as response:
                return response.status, response.read().decode()
        except urllib.error.HTTPError as e:
            text = e.read().decode(errors="replace")
            try:
                text = json.loads(text)["error"]
            except (ValueError, KeyError, TypeError):
                pass
            raise AgentOSError(e.code, text) from None

    def me(self):
        """Your name, sandbox, network access and who you may message."""
        return json.loads(self._call("GET", "/v1/me")[1])

    def goal(self):
        """The current goal, as set by the human."""
        return Goal(**json.loads(self._call("GET", "/v1/goal")[1]))

    def receive(self, timeout=None, _source=""):
        """Wait for the next message: highest priority first, and the human first
        among equals. Returns None if `timeout` seconds pass.

        Asking for the next message tells AgentOS you have finished the last one. If
        you stop before that, you get the last one again after a restart.
        """
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            wait = 25 if deadline is None else max(0, min(25, deadline - time.monotonic()))
            status, text = self._call("GET", f"/v1/messages/next?wait={wait:.3f}{_source}", timeout=wait + 30)
            if status == 200:
                m = json.loads(text)
                return Message(m["id"], m["text"], m["from"], m["source"] == "human", m["kind"], m["priority"], m["sent_at"])
            if deadline is not None and time.monotonic() >= deadline:
                return None

    def get_user_input(self, timeout=None):
        """Like receive(), but only messages from the human."""
        return self.receive(timeout, "&from=human")

    def send_message_to_agent(self, to, text, priority="normal"):
        """Send to another agent. Priority is low, normal or high."""
        body = json.dumps({"to": to, "text": text, "priority": priority}).encode()
        return json.loads(self._call("POST", "/v1/messages", body)[1])["id"]

    def send_message_to_user(self, text):
        """Send the human a result or a question."""
        return self.send_message_to_agent("user", text)

    def save_state(self, key, value):
        """Keep any JSON value across restarts."""
        self._call("PUT", "/v1/state/" + urllib.parse.quote(key, safe=""), json.dumps(value).encode())

    def load_state(self, key, default=None):
        try:
            return json.loads(self._call("GET", "/v1/state/" + urllib.parse.quote(key, safe=""))[1])
        except AgentOSError as e:
            if e.status == 404:
                return default
            raise


agent = Agent()
