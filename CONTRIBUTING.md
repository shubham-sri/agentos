# Contributing

Thank you for looking. AgentOS is young, and being told what is wrong with it is as
useful as code.

## Good places to start

- **Try to break out.** Add an attack to `internal/engine/testdata/hostile/main.py`. If it
  works, please report it privately, as [SECURITY.md](SECURITY.md) explains.
- **Run it with a real model provider** and say what happened. So far only the simulator
  has been used.
- **Run it on your Linux system** and report what differs.
- **Add a framework.** Most need only a small file in `internal/project/presets` and an
  example in `examples/frameworks`.
- **Help design the guard.** It has to notice an agent drifting from its goal without
  stopping good work. Open an issue with ideas or example cases.

## Working on the code

You need Go 1.27 or later, and Podman for the container tests.

```sh
make test      # fast, no containers
make e2e       # real containers
make examples  # every framework; downloads about 3 GB the first time
```

Please open an issue before a large change. Keep each pull request to one thing, with a
test that fails without it.

Two rules keep the design safe:

- An agent's identity, and whether a message is from a human, come from the connection it
  arrived on, never from what a request says or what a model thinks.
- A setting that is not enforced must be an error, so that nothing looks protected when
  it is not.
