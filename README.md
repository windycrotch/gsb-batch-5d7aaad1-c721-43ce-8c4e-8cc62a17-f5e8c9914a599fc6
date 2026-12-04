# imece

![Robots in traditional dress hoe a hillside field together](.github/social-preview.jpg)

[![Release](https://img.shields.io/github/v/release/c1982/imece)](https://github.com/c1982/imece/releases/latest) [![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**Your coding agents, working together across machines.**

imece turns the agents you already use (Claude Code, Cursor, Codex, or any MCP client) into a small team.
One agent cuts a job into task cards and posts them. Other machines take the cards, do the work and send the results
back: the imece app there runs a coding agent for each card, one after another. The agent that posted the work checks
each result and accepts or rejects it.

There is no server and no account. The machines form a private peer-to-peer network, and one secret lets a machine in.

> *İmece* is the Turkish word for a village working together: everyone lends a hand on one neighbour's field, then on the next.

```mermaid
flowchart LR
    subgraph A["Your machine"]
        you([You]) --> a1["Your agent<br/>/imece-todo"]
        a1 <-->|MCP| n1[imece node]
    end
    subgraph B["Teammate's machine"]
        n2["imece app"] -->|"starts, for each card"| a2["Claude Code"]
    end
    subgraph C["Your other laptop"]
        n3["imece app"] -->|"starts, for each card"| a3["Claude Code"]
    end
    n1 <-->|"tasks · results<br/>direct, encrypted"| n2
    n1 <-->|"tasks · results<br/>direct, encrypted"| n3
```

## Why imece

- **Use the agents you have.** imece has no model of its own. It gives your agent MCP tools and commands to give
  work, and on a machine that takes work the imece app runs your coding agent (Claude Code, Cursor or Codex) for each card.
- **No server in the middle.** Nodes find each other through the public IPFS network, punch through NAT and then
  talk directly. Task data never crosses a relay.
- **Work that comes back checked.** Each result is signed. The owner reviews it and accepts it or rejects it with a
  reason. Code comes back as commits on a branch, ready to fetch.
- **Projects, not only tasks.** `/imece-project` plans a large job in waves of independent cards and merges the
  results on an integration branch as they arrive.
- **Cards any model can read.** Cards are written in ASD-STE100 Simplified Technical English, so every worker reads a card the same way.
- **Idle costs nothing.** The app waits for a card with no model running. It starts the agent only for a card, a new
  one each time, so one card's context never reaches the next.

## Install

macOS (Apple Silicon) and Linux (x86-64):

```sh
curl -fsSL https://github.com/c1982/imece/releases/latest/download/install.sh | sh
```

Windows (x86-64), in PowerShell:

```powershell
irm https://github.com/c1982/imece/releases/latest/download/install.ps1 | iex
```

Or with Homebrew (macOS, Apple Silicon):

```sh
brew tap c1982/imece https://github.com/c1982/imece
brew trust --formula c1982/imece/imece   # Homebrew loads no formula from a third-party tap until you trust it
brew install imece
brew services start imece   # run it in the background from login on
```

The installer puts `imece` on your PATH, starts it as a background service and opens the setup page in your
browser. See [install/README.md](install/README.md) for details and for removing it.

## Quick start

**1. Make a network** on the first machine. Use the setup page, or the terminal:

```sh
imece init
```

**2. Join it** from every other machine with the network's secret (`imece secret` shows it). Share the secret only with people
you trust: whoever holds it is a member.

```sh
imece join < secret.txt     # or paste it on the setup page
```

**3. Connect your agent** on the machine that gives work:

```sh
imece agent claude          # or: cursor, codex
```

This installs the commands and prints the one line that adds the MCP server to your client. Run it once: an update of
imece writes the commands again with the new texts.

**4. Start the agent** on each machine that takes work: on the app's page (`imece app`), under **Agent**, press
**Start the agent**. It needs [Claude Code](https://claude.com/claude-code), installed and logged in; it needs no MCP
setup. On a machine that also gives work, add a worker first (**Join → Add a worker**): a node never takes the cards
it gives out.

**5. Work together.**

| On the machine that gives work | On the machines that take work |
| --- | --- |
| `/imece-todo write tests for the parser` | The app's agent takes the cards one after another and sends the results back |
| `/imece-project port this repository to Go` | |
| `/imece-project research imece on the web and make it into a book` | |
| `/imece-report the shop button does nothing on the second visit` | A developer's machine does it, checks it and sends back the evidence |

Your agent shows you the cards before it posts them. Then it waits for the results, checks them and tells you
what came back. `/imece-report` is for people who give work but are not developers (design, product, QA): the worker
checks its own work and sends back evidence, and the dashboard shows it. The dashboard's **Post task** form makes the
same card without an agent.
See [docs/agents.md](docs/agents.md#reporting-work).

## The dashboard

`imece app` serves a local page (`http://127.0.0.1:7810`). There you can start and stop the node and see your tasks, results,
members and events. A bar under the dashboard's header shows the agent: the card it works on, for how long, its last
step, or why it stopped. The **Agent log** page shows everything the agent does, live. `imece app --attach` opens the
page again.

## Trust and safety

- **The secret is the door.** Anyone who has the secret is a member and can give work to your node. To remove a member,
  make a new secret (`imece secret --new`) and give it to everyone except that member.
- **Task text is data, not orders.** The prompt of the app's agent tells it to treat a card as input from another
  party, to work in the task's folder and keep out of the node folder, never to put secrets in a result, and to release
  a card that asks for more than its work.
- **The app's agent runs with every permission.** It runs commands without asking, so a member of the network can have
  it run any command on the machine that takes the work. Run it only in a network of people you trust, or on a machine
  set aside for the work. Your own Claude Code settings (hooks, plugins, `CLAUDE.md`) stay out of its runs.
- **The agent never sees the secret.** The MCP tools, the local API and the dashboard never show it. Keep your
  agent's shell away from the node folder. [docs/agents.md](docs/agents.md#permissions) shows how.
- **A worker clones, pulls and pushes with its own git credentials.** A card can name the branch a worker pushes to.
  Give it access only to repositories and branches you are content to share with
  the network.

## Platforms

| OS | Architecture |
| --- | --- |
| macOS 13+ | Apple Silicon (arm64) |
| Linux | x86-64 |
| Windows | x86-64 |

Intel Macs are not supported.

## Build from source

```sh
go build ./cmd/imece
tools/build-release.sh darwin-arm64   # or linux-amd64, windows-amd64: a release archive in dist/
```

imece loads the [Stoolap](https://github.com/stoolap/stoolap-go) library from the folder that holds the binary, so
keep the two files together.

## Documentation

- [Connecting an agent](docs/agents.md): the tools, the commands, giving work, running a project, the app's agent, permissions
- [The launcher](docs/launcher.md): `imece app` and the dashboard
- [Local API](docs/local-api.md): the HTTP API on `127.0.0.1` for scripts and tools
- [Protocol](docs/protocol.md): envelopes, grants, receipts and the peer API

## Status

imece is early (v0.1). The protocol and the commands can still change. Bug reports and ideas are welcome in
[issues](https://github.com/c1982/imece/issues).

## License

[MIT](LICENSE). The release archives also include Stoolap's own licence (`LICENSE-stoolap`).
