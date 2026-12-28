# AgentOS

Runs AI agents, in any language or framework, in locked containers. An agent starts with
no internet, no API keys and no access to your files, and you allow only what it needs.

![The live page: two agents, their messages and each model answer as it arrives](docs/live-page.png)

**Status: phase 3 of 6.** The sandbox, messages, goals, model gateway, live page and
framework presets work. The guard and snapshots are not built yet. `sandbox.toml` rejects settings for features that
do not exist, so nothing looks protected when it is not.

Until the guard exists, nothing checks whether an agent's message or behaviour fits the
goal. `can_message` decides who may talk to whom, and that is all.

## Start

You need a Mac or Linux with [Podman](https://podman.io) running. On a Mac, run
`podman machine init` once and `podman machine start` first.

Download the archive for your system from
[Releases](https://github.com/shubham-sri/agentos/releases) (`darwin` is macOS, `arm64`
is Apple silicon), then:

```sh
tar xzf agentos_darwin_arm64.tar.gz
./agentos init my-agent --template python   # or typescript
cd my-agent
../agentos dev                              # runs, and restarts when you save
```

If macOS refuses to open it because it is not signed by Apple, run
`xattr -d com.apple.quarantine agentos`, or build it yourself.

To build it, you also need Go 1.27 or later. The commands below use this copy:

```sh
git clone https://github.com/shubham-sri/agentos && cd agentos
make build                                  # creates bin/agentos
```

To use an agent you already have, run `agentos init` in its folder and check `command`
in `sandbox.toml`. `agentos help` lists every command.

## See it work, without an API key

```sh
bin/agentos simulate                               # terminal 1: a pretend model provider
cd examples/langgraph                              # terminal 2
SIM_KEY=sim-key ../../bin/agentos run
```

Open the address it prints, choose `researcher`, and send:
`Use find_price for product=clinicdesk, then ask_writer to compare it`

The simulator follows fixed rules and is not a model: it calls the tools your message
names, then answers. `examples/frameworks` does the same with six other frameworks.

## Models

An agent needs no internet and no key to call a model. It calls a local address; AgentOS
checks the request, adds your key, and passes the answer back.

```toml
[agents.main]
framework     = "langgraph"                # optional, see below
models        = ["anthropic/claude-haiku-5-5", "myllm/my-model"]
max_spend_usd = 5                          # needs prices, below

[providers.myllm]                          # openai and anthropic are built in
format   = "openai"                        # openai | anthropic | raw
base_url = "https://llm.example.com/v1"
key_env  = "MYLLM_API_KEY"                 # the variable's name, not the key
[providers.myllm.prices]
"my-model" = [0.5, 1.5]                    # dollars per million tokens, in and out
[providers.anthropic.prices]
"claude-haiku-5-5" = [0.1, 0.5]
```

Set the keys where you run `agentos`. `OPENAI_BASE_URL` and `ANTHROPIC_BASE_URL` are set
inside the container, so most code works unchanged. Use `AGENTOS_MYLLM_URL` to pick a
provider in code. Do not write a provider's real address in the code: the sandbox blocks
it, and `run` and `build` warn when they find one.

- `"myllm/*"` allows every model of a provider. A `raw` provider allows only that form.
- With several providers of one format, `default_provider` says which one the usual
  variables point to.
- Provider features that use the internet are refused, such as web search, remote MCP
  servers and links to images, because they would get around the sandbox.
  `allow_provider_tools = true` permits them.
- The call that crosses `max_spend_usd` still finishes. The total is kept between runs;
  raise the limit to go on.

### Frameworks

`framework` sets what each one needs, such as turning off tracing that would be blocked:
`langgraph`, `langchain`, `crewai`, `openai-agents`, `autogen`, `llamaindex`,
`claude-agent-sdk`, `vercel-ai-sdk`. To add or change one, write `presets/<name>.toml`
beside `sandbox.toml`; [these](internal/project/presets) are the built-in ones.

Frameworks that speak MCP get the message, goal and state tools at `$AGENTOS_MCP_URL`.

## Watch it live

`agentos run` prints the address of a page where you can follow every message and model
answer, send messages and change the goal. `agentos ui` prints it again. The address
contains a token: anyone on this machine who has it can speak to your agents as you.

The page uses this stream, which you can read too:

```sh
curl -N -H "Authorization: Bearer $(cat ~/.agentos/<sandbox>/token)" \
  http://127.0.0.1:7080/v1/stream      # or /v1/agents/<agent>/stream
```

```
id: 1798473661234:researcher:12
event: llm.update
data: {"provider":"openai","update":{...the provider's JSON...}}
```

`turn.start` and `turn.end` mark each model call. Send the last `id` as `Last-Event-ID`
to go on after a break, or add `?from=start` for everything still kept. The port differs
if 7080 is taken.

## Messages and goals

```sh
agentos send "Start with clinic A" --to main --priority high   # no --to: every agent
agentos goal set "Compare only three tools"                    # --agent main: just its part
agentos goal                # current goals; "goal history" shows every version
agentos inbox               # what agents sent you
agentos logs --follow
```

These also work while the sandbox is stopped; agents get the messages on the next run.
`send` never changes the goal. If you edit a goal in `sandbox.toml`, the new text replaces
the current goal on the next run or command.

Python agents can import the SDK without installing it:

```python
from agentos_sdk import agent

while True:
    message = agent.receive()          # highest priority first, you before other agents
    if message.is_human:               # decided by AgentOS; an agent cannot fake it
        agent.send_message_to_agent("writer", message.text)
    agent.send_message_to_user("Done: " + message.text)
```

It also has `get_user_input()` (only your messages), `goal()`, `me()`, `save_state(key,
value)` and `load_state(key)`. Other languages use HTTP at `$AGENTOS_URL`:

| Request | Does |
|---|---|
| `GET /v1/messages/next?wait=20` | Next message as JSON, or 204 if none came in 20 seconds. Add `&from=human` for yours only |
| `POST /v1/messages` | Send `{"to": "writer", "text": "...", "priority": "high"}`. Use `"to": "user"` to reach you |
| `GET /v1/goal`, `GET /v1/me` | The current goal; the agent's name and access |
| `GET`, `PUT /v1/state/<key>` | Saved text, private to each agent |

- Asking for the next message marks the last one as done. An agent that crashes first gets
  that message again, so it may see the same one twice.
- Agents may use low, normal and high. Only you can send `urgent`.
- BusyBox `wget` (Alpine) needs `-Y off`, or it sends every POST as a GET.

## Packages

They are installed when the image is built, because a running agent has no internet by
default. AgentOS uses the first of these it finds in the agent's code folder:

| File | Result |
|---|---|
| `Containerfile` | Your own image |
| `requirements.txt` | Python image with those packages |
| `package.json` | Node image with those packages |
| `go.mod` | Compiled program, run with `command = ["agent"]` |

`run` and `dev` build when these files change. `agentos build` forces a build. Building
runs package install scripts with internet access, so only build code you trust.

## Access

Every agent starts with `access = "minimal"`. Any value can be changed:

```toml
[agents.main.access]
profile       = "minimal"          # minimal | standard | elevated
network       = "allowlist"        # none | allowlist | open (public internet only)
allow_hosts   = ["api.example.com", "*.example.org", "example.net:8443"]
cpus          = 1.0
memory_mb     = 512
pids          = 128
tmp_mb        = 64
env_from_host = ["MY_API_KEY"]     # the agent can read this value
mounts        = ["./data:/data:ro"]
can_message   = ["writer"]         # agents it may message; "*" means all
```

By default a minimal agent can message only you; standard and elevated agents can
message every agent in the sandbox.

| Profile | Network | CPU | Memory | Processes |
|---|---|---|---|---|
| minimal | none | 0.5 | 256 MB | 64 |
| standard | hosts you list | 1 | 1 GB | 256 |
| elevated | public internet | 2 | 4 GB | 1,024 |

Inside the container:

- `/agent` is a read-only copy of your code, without `.git`, `node_modules` and virtual environments
- `/workspace` is kept between runs, in the Podman volume `agentos.<sandbox>.<agent>.workspace`
- `/tmp` is emptied after each run
- `/opt/agentos` holds the Python SDK, read-only

## How it is contained

Each agent container shares the network of a second, networkless "pipe" container, so
loopback is all it can reach. The pipe forwards to the `agentos` process, which applies
the access rules. That process knows which agent is calling from the pipe itself.

Agents have no root, no capabilities, a read-only system and a strict system-call filter.
The proxy checks the host name against your list, then checks that the address it
connects to is public, so an allowed name cannot lead to your own network.

Limits to know about:

- Containers share a Linux kernel. For code from strangers, add gVisor or a micro-VM.
- HTTPS is not decrypted. An allowed host can receive anything the agent can read.
- Programs that ignore `HTTP_PROXY` and `HTTPS_PROXY` cannot connect, even to allowed hosts.
- `/workspace` has no size limit yet.
- Messages, goals and logs are stored unencrypted in `~/.agentos/<sandbox>/state.db`.
- If `agentos` itself is killed, agents keep running, cut off, until the next `run` or `stop`.

## Roadmap

The goal is a place where any agent can run and you stay in charge: it does what you
asked, touches only what you allowed, and stops when it goes off course.

| Phase | Status |
|---|---|
| 1. Sandbox: locked containers and access levels | Works |
| 2. Messages and goals: priority queues, goals only you can change | Works |
| 3. Models and frameworks: gateway, live page, MCP, seven frameworks | Works with a simulated provider; needs testing with real ones |
| 4. Guard: watches for drift and attacks, then saves state, stops the agents and alerts you | Next |
| 5. Agent cards: agents on different machines, over A2A | Planned |
| 6. Operations: fuller dashboard, several guards, optional Kubernetes | Planned |

This is early and will have mistakes. Help is welcome: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Security

Found a way out? Please report it privately, as [SECURITY.md](SECURITY.md) explains.

## Tests

```sh
make test   # fast, no containers
make e2e    # real containers, including agents that try to break out, pose as you or find your key
make examples  # every example framework, against the pretend provider; downloads about 3 GB
```

## Licence

[MIT](LICENSE)
