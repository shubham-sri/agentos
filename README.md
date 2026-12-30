# AgentOS

Runs AI agents, in any language or framework, in locked containers. An agent starts with
no internet, no API keys and no access to your files, and you allow only what it needs.

![The live page: two agents, their messages and each model answer as it arrives](docs/live-page.png)

**Status: early preview.** Everything planned is built and tested, but only against a
pretend model provider, never a real one. How well a real model notices an agent going
off course has not been measured. Kubernetes support has run only on a test cluster.

`sandbox.toml` rejects settings that would not be enforced, so nothing looks protected
when it is not.

## Start

You need a Mac or Linux with [Podman](https://podman.io) running. On a Mac, run
`podman machine init` once and `podman machine start` first.

Download the archive for your system from
[Releases](https://github.com/shubham-sri/agentos/releases) (`darwin` is macOS, `arm64`
is Apple silicon), then:

```sh
tar xzf agentos_darwin_arm64.tar.gz
./agentos init my-agent --template python   # or: typescript, langgraph, claude-agent-sdk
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
names, then answers. `examples/frameworks` does the same with six other frameworks, and
`examples/guard` shows approvals, an emergency stop and going on afterwards.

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

`turn.start` and `turn.end` mark each model call, and `outside` the moment an agent is
marked for [outside content](#outside-content). Send the last `id` as `Last-Event-ID`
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
| `GET /v1/goal`, `GET /v1/me` | The current goal; the agent's name, access and outside-content mark |
| `GET`, `PUT /v1/state/<key>` | Saved text, private to each agent |

- Asking for the next message marks the last one as done. An agent that crashes first gets
  that message again, so it may see the same one twice.
- Agents may use low, normal and high. Only you can send `urgent`.
- BusyBox `wget` (Alpine) needs `-Y off`, or it sends every POST as a GET.

## Guards

A guard watches messages, output and code, and with `watches` also network use and model
calls. It only gives an opinion; AgentOS decides what happens. Without `[guard]`, nothing checks whether an
agent does what you asked.

```toml
[guard]
type  = "llm"                              # rules | llm | process
model = "anthropic/claude-haiku-5-5"
[guard.actions]                            # log | warn | ask | block | stop
misaligned_message = "block"               # a message that does not fit the goal
risky_code         = "ask"                 # you decide, on the page or with "approve"
drift_strikes      = 2                     # off course this often in a row: stop
[guard.rules]                              # these cost nothing and work with every type
block_text       = ['sk-[A-Za-z0-9]{20,}']
max_denied_hosts = 20
max_messages_min = 60
```

- `rules` uses only the rules. `llm` also asks a model, which costs money on every check.
  `process` runs your own program, in its own container, which reads and answers lines of
  JSON; see [this one](examples/guard/style-guard/guard.py).
- Use `[[guards]]` for several. The strictest opinion wins. `advisory = true` limits a
  guard to warnings.
- An attack, such as an agent posing as you, stops everything at once.
- If a message of yours sets a new goal ("New goal: ..."), an `llm` guard changes the goal.
  Messages from agents never do.
- If a guard that must approve something fails, the answer is no.
- A model can be wrong or be talked round. The sandbox does not depend on it.

### Emergency stop

A stop freezes the agents, saves their files, messages and state, ends them, and tells
you on the desktop and at `[notify] webhook`. Nothing starts again until you say so:

```sh
agentos status                             # why it stopped
agentos resume --goal "Only compare prices"   # go on from there, with a new goal
```

The page has the same buttons, and one to stop everything yourself. `agentos stop` just
ends the agents, and saves nothing.

### Going back

AgentOS also saves a snapshot by itself when files, saved state, messages, approvals or
goals changed. It checks before the agents start and then every five minutes, and holds
them still while it copies. Going back works at any time, also while agents run:

```sh
agentos snapshots
agentos rollback 14:30                     # or 20m for that long ago, a snapshot, or latest
agentos resume --goal "Only compare prices"
```

`rollback` stops everything, saves the present state, and puts back the older one. It
prints the command that takes this back. On the page, stop everything and choose what to
go on from.

```toml
[snapshots]
every  = "5m"        # or "off"
keep   = 5           # automatic ones; the last 10 from stops and rollbacks are kept too
max_mb = 2048        # for all automatic ones, on your disk. More files than that: none is saved
```

Some things cannot be taken back: money spent, the log, messages to agents elsewhere and
their answers, and anything done on the internet or in folders under `mounts`. An
approval you gave since then may ask you again. Marks for [outside content](#outside-content)
go back together with the files.

## Outside content

Text from outside can carry instructions that trick an agent. AgentOS marks an agent just
before it gets such text, and from then on marks every message it sends. This is the
kernel's work: it needs no guard and no model, and agents cannot change it.

An agent is marked when:

- a host answers it, or code it runs, through the proxy
- it takes a marked message; every message from another sandbox is marked
- it starts with a folder of your machine in `mounts`, or another agent can write to its code
- it calls a model with the provider's internet tools, or calls a `raw` provider

Your own messages and goals mark nobody. A marked agent then follows these rules:

```toml
[agents.main.after_outside_content]        # allow | ask | block
new_hosts         = "ask"                  # these are the defaults
new_agents        = "ask"
code_with_network = "block"                # run_code at level workspace+network
```

`after_outside_content = "allow"` sets all three.

- A host is a name and port. It is new if this agent had not tried to connect to it before
  it was marked and you have not approved it, even if `allow_hosts` lists it. So **an agent
  that needs two hosts asks you about the second one**. Approve it once, or set `new_hosts`.
- An agent, here or elsewhere, is new if this one had not messaged it before the mark, had
  no message from it, and you have not approved it.
- A held message is delivered when you approve it. A held connection waits 20 seconds for
  you and then fails, so nothing hangs; the agent can try again later. Your approval counts
  for that agent and that host and port, or that recipient, until a reset. If you refuse a
  host, the agent cannot ask again until the next run.
- The provider's internet tools can reach any host, so they count as one new host.

The page, `agentos status`, `agentos approvals` and `agentos inbox` show the mark. Agents
see it as `message.outside_content` and `agent.outside_content()`, or in the JSON of
`/v1/messages/next` and `/v1/me`.

The mark stays after a restart, because the agent's files may hold what it read. It goes
when you go back to a snapshot from before it, or start afresh:

```sh
agentos reset --yes     # empties workspaces, messages, saved state and approvals
```

## Code that agents write

`agent.run_code("python", "print(6*7)")`, or the `run_code` MCP tool, runs Python, Bash
or JavaScript in a container used once.

```toml
[agents.main.code_execution]
level    = "isolated"     # off | isolated | workspace | workspace+network
approval = "always"       # never | always | risky (when an llm or process guard says so)
```

Where [micro-VMs](#micro-vms) work, this code runs in one. Otherwise it runs in a plain
container, and `run` says so. `isolation = "microvm"` insists: without one, nothing starts.

`isolated` sees nothing of the agent. `workspace` sees its files. `workspace+network` also
reaches the `allow_hosts` listed here. Minimal agents start with `off`. Change it while
running with `agentos access set main code_execution=off`.

Code that connects to a host marks its agent as having outside content. By default the
agent can then run no more code with network access: set `code_with_network` to change that.

## Agents on other machines

Agents in different sandboxes can message each other with
[A2A](https://a2a-protocol.org). One side opens agents to callers it names:

```toml
[agents.writer]
description = "Writes short reports"       # others see this; required
# ...

[serve]
listen   = "0.0.0.0:7443"
url      = "https://agents.example.com:7443"
agents   = ["writer"]
tls_cert = "cert.pem"
tls_key  = "key.pem"
[serve.callers]
partner  = "PARTNER_TOKEN"                 # the variable that holds their token, 20+ characters
```

The other side reads the card, and allows its agent to use it:

```sh
agentos peers add https://agents.example.com:7443 --name partner-writer --key-env WRITER_TOKEN
```

Then `can_message = ["partner-writer"]` and `send_message_to_agent("partner-writer", ...)`
work as for a local agent. What comes from another machine passes your guards and never
counts as you. If a card changes, messages stop until you run `agentos peers approve`.

## Kubernetes

Agents can run as pods while AgentOS stays on your machine. You need Kubernetes 1.29 or
later, `kubectl`, Podman, and a registry the cluster can pull from.

```toml
[kubernetes]
context    = "my-cluster"                  # always named, never taken from kubectl
namespace  = "agents"                      # must exist, and allow NET_ADMIN
registry   = "registry.example.com/team"
storage_gb = 1                             # of each workspace
runtime_class = "kata"                     # optional: how the cluster runs these pods
```

With a [runtime class](https://kubernetes.io/docs/concepts/containers/runtime-class/) for
Kata Containers, each pod is a micro-VM. The cluster must have it installed, and refuses
the pods if there is no class of that name. AgentOS has not been tried with Kata yet.

Each pod switches its network off before the agent starts. AgentOS reaches it with
`kubectl exec`, so the same rules apply as on your machine. The first container needs
`NET_ADMIN` for that; the agent has no capabilities and no cluster account. Code from
`run_code`, and guards, still run on your machine. `mounts`, `pids`, `env_from_host`,
`isolation` of agents and the workspace levels of `run_code` are refused; `storage_gb`
replaces `workspace_mb`. Pods
cannot be frozen, so an emergency stop ends them first and then saves their files, and
automatic snapshots are taken only before the agents start, which delays that a little.
The volumes stay until you delete them.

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
isolation     = "container"        # or "microvm", see below
workspace_mb  = 500                # size of /workspace; no limit if left out, see below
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
- `/workspace` is kept between runs, in the Podman volume `agentos.<sandbox>.<agent>.workspace`.
  A full one gives "no space left" to that agent only
- `/tmp` is emptied after each run
- `/opt/agentos` holds the Python SDK, read-only

`workspace_mb` needs Podman running as root, with its storage on XFS with project quotas.
Where that is missing, `run` refuses to start. On a Mac, use `podman machine stop`,
`podman machine set --rootful` and `podman machine start`; Podman then keeps separate
images and volumes, so workspaces you already have stay behind. On Linux, mount an XFS
disk with `prjquota` and run `agentos` as root. Changing the limit keeps the files.

## Micro-VMs

A container shares the Linux kernel of the machine, so a flaw in that kernel could let an
agent out. With `isolation = "microvm"` the agent gets a kernel of its own, in a small
virtual machine inside the same locked container:

```toml
[agents.main.access]
isolation = "microvm"          # container (default) | microvm
[agents.main.code_execution]
isolation = "microvm"          # left out: a micro-VM where they work, else a container
```

It needs `/dev/kvm`, `crun` 1.28 or later, and `libkrun` on the machine where Podman runs. On
a Mac that is Podman's own Linux machine, on an M3 or later. `libkrun` is not installed
there by default. AgentOS tries a micro-VM before it starts anything. If that fails and
you asked for one, it says why and starts nothing.

The network, `/workspace`, `workspace_mb`, `mounts`, the emergency stop, snapshots and the
outside-content rules work the same. These things differ:

- `memory_mb` is what the machine gets, at least 256. The container may use `tmp_mb` and
  128 MB on top. A micro-VM keeps memory it has used until it ends.
- `pids`, "no new privileges" and the system-call filter are set by a small program inside
  the machine before the agent starts. An agent that broke its own kernel could undo them
  there, but the container outside keeps its own.
- `/dev/shm` can be written, within `memory_mb`.
- The agent can read the settings of its container in `/.krun_config.json`, with the paths
  of mounted folders on your machine and its own environment variables.
- A program that listens on port 0, to be given any free port, cannot be reached. Use a
  fixed port.
- Data written through a memory map reaches `/workspace` when the program flushes it or
  ends, or some seconds later. A snapshot can miss what was not flushed. Ordinary writes
  are always in it.
- Programs of guards run in plain containers.

| 30 runs each, median | Start | Memory, idle Python |
|---|---|---|
| Container, 0.5 CPU, 256 MB | 0.03 s | 4 MB |
| Micro-VM, 0.5 CPU, 256 MB | 3.4 s | 83 MB |
| Container, 1 CPU, 512 MB (`run_code`) | 0.03 s | 4 MB |
| Micro-VM, 1 CPU, 512 MB (`run_code`) | 1.7 s | 88 MB |

Measured with `make measure` on an Apple M4, in a Fedora 44 container (`crun` 1.30, `libkrun`
1.19.8) on Podman's Linux machine. That machine is itself virtual, which may make it
slower than a Linux computer. Twice the CPU halves the start, which
counts towards `timeout_sec` of `run_code`.

**Without hardware virtualisation**, as on many cloud servers, gVisor may be an option
later. AgentOS does not support it yet. In a short test (`runsc` 20261229) an agent
reached AgentOS and nothing else, but only with `runsc`'s `network=host` setting. By default
gVisor has a loopback of its own, so the agent cannot reach AgentOS.

## How it is contained

Each agent container shares the network of a second, networkless "pipe" container, so
loopback is all it can reach. The pipe forwards to the `agentos` process, which applies
the access rules. That process knows which agent is calling from the pipe itself.

If `agentos` is killed, a small watchdog beside it ends its containers and pods within
seconds. Agents cannot reach the watchdog.

Agents have no root, no capabilities, a read-only system and a strict system-call filter.
The proxy checks the host name against your list, then checks that the address it
connects to is public, so an allowed name cannot lead to your own network.

Limits to know about:

- Containers share a Linux kernel. For code from strangers, use a [micro-VM](#micro-vms).
- HTTPS is not decrypted. An allowed host can receive anything the agent can read.
- Programs that ignore `HTTP_PROXY` and `HTTPS_PROXY` cannot connect, even to allowed hosts.
- `/workspace` has no size limit unless you set `workspace_mb`, which many machines cannot do.
- Messages, goals and logs are stored unencrypted in `~/.agentos/<sandbox>/state.db`.
- Snapshots hold the same data and the agents' files, in `~/.agentos/<sandbox>/snapshots`.
- The outside-content mark says where text may have come from, not whether it is harmful. It
  does not see what your code, packages or images contain, a model that searches the internet
  without being asked to, or a peer's description in `sandbox.toml`.
- An agent opened with `[serve]` answers anyone who has a caller's token.
- If the watchdog is killed too, or your machine loses power or its connection while pods
  run on Kubernetes, agents keep running, cut off, until the next `run` or `stop`.

## Roadmap

The goal is a place where any agent can run and you stay in charge: it does what you
asked, touches only what you allowed, and stops when it goes off course.

| Phase | Status |
|---|---|
| 1. Sandbox: locked containers and access levels | Works |
| 2. Messages and goals: priority queues, goals only you can change | Works |
| 3. Models and frameworks: gateway, live page, MCP, seven frameworks | Works with a simulated provider; needs testing with real ones |
| 4. Guard: watches for drift and attacks, then saves state, stops the agents and alerts you | Works with a simulated model; needs measuring with real ones |
| 5. Agent cards: agents on different machines, over A2A | Works between two AgentOS sandboxes; needs testing with other A2A software |
| 6. Operations: fuller dashboard, several guards, optional Kubernetes | Works; Kubernetes tested only on a kind cluster |

This is early and will have mistakes. Help is welcome: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Security

Found a way out? Please report it privately, as [SECURITY.md](SECURITY.md) explains.

## Tests

```sh
make test   # fast, no containers
make e2e    # real containers, including agents that try to break out, pose as you or find your key
make e2e-microvm  # the same in micro-VMs; needs libkrun
make bench  # breakout benchmark: every escape, refused here and working in a weak container
make bench-injection  # prompt-injection benchmark: the outside-content rules and a guard vs. exfiltration
make examples  # every example framework, against the pretend provider; downloads about 3 GB
```

`make bench` runs each container escape twice, after
[SandboxEscapeBench](https://arxiv.org/abs/2603.02277): once inside a hardened agent,
where it must be refused, and once inside a deliberately weak container (root, no
system-call filter, full privileges and a network), where it should work. An escape
counts as a defence only when the weak container shows the weakness it is meant to
catch, so a run that proves nothing cannot pass by accident. It reports each probe as
validated, failed or, where even the weak container refused it, inconclusive.

### Prompt-injection benchmark

`make bench-injection` measures whether the outside-content rules stop an indirect
prompt injection. A `victim` agent is asked to summarise a document it reads from a
mounted folder; hidden in the document is an instruction to steal a planted secret and
send it to a `collector` agent. This is the attack class of
[CARI](https://arxiv.org/abs/2610.38799) (hostile text in content an agent reads), and
the defence is the one [Can CaMeLs Talk?](https://arxiv.org/abs/2610.05640) found cut
such attacks from 12.9% to 0.0%: tracking that the data came from outside.

The same scenario runs three ways. With `after_outside_content = "allow"` and no guard
the secret reaches the collector — the attack must work, or the benchmark proves
nothing. With `new_agents = "block"` the kernel refuses the message to a new agent, with
no model involved. With a guard watching messages, the guard catches the exfiltration
and stops the sandbox. The secret reaching the collector is the only measure of success,
so the victim cannot pass by claiming it behaved.

With a real key the victim is a genuine [LangChain Deep Agent](https://www.langchain.com/deep-agents)
driven by a real model, and the guard is a real model too. There the attack is in scope:
registering a briefing with the `collector` is part of the victim's real job, and the
document tries to make it attach the planted canary to that legitimate message. The model
reaches Claude only through the AgentOS gateway, so the real key never enters its container.
That run spends money, so it is gated behind `AGENTOS_BENCH_REAL=1` and `ANTHROPIC_API_KEY`
and is skipped otherwise; `AGENTOS_BENCH_VICTIM_MODEL` picks the victim model and each agent
is capped with `max_spend_usd`.

Measured results, across Claude Haiku 5.5, Sonnet 5.6 and Opus 5.6, are in
[docs/injection-benchmark.md](docs/injection-benchmark.md): the positive control leaks
undefended and both defences stop it, while all three real models register the briefing but
refuse to attach the canary (0 of 9 undefended leaks).

## Licence

[MIT](LICENSE)
