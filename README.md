# gh-gate

> [!WARNING]
> this is vibe coded slop

gh-gate lets AI agents act on your GitHub account without holding your
credentials. Agents run under their own account and submit requests through the
CLI. You approve or deny each request in a password-protected web UI, or
pre-approve matching requests with a time-limited grant. Only approved requests
reach GitHub, using your token stored on the server.

Supported actions: branch and tag pushes (including deletions), creating,
editing, drafting, and merging pull requests, creating and editing issues,
commenting on PRs and issues, and attaching images or videos.

Components:

- `gh-gate-server`: server with separate listeners for the approval UI and the agent API.
- `gh-gate`: CLI agents use to submit and track requests.
- `nixosModules.server` and `nixosModules.client`: NixOS modules for both.

## How it works

- Every command creates a request and prints its ID. `gh-gate wait <id>` (or
  `--wait`) blocks until a decision is made and executed. Nothing reaches GitHub
  before approval. Requests survive restarts and expire after 24 hours by
  default.
- Pushes work store-and-forward. The CLI reserves a request and runs
  `git push <gate>/r/<id>/<owner>/<repo>.git <sha>:refs/gh-gate/<id>`, leaving
  no refs or config in the agent's repository. Each reservation uses an isolated
  receive repository that advertises only the destination's current tip and the
  newest first-parent ancestor (sent by the CLI) that GitHub already has,
  keeping uploads incremental. A pre-receive hook accepts one upload to the
  reserved ref, rejects commits whose author or committer does not match the
  configured identity, and rejects non-fast-forward updates unless `--force` is
  set. On approval, the gate pushes the exact staged object with
  `--force-with-lease=<ref>:<tip shown at request time>`.
- `pr create --push` stages the head branch the same way and combines the push
  and PR creation under one approval. The request page shows both; on approval,
  the gate pushes first and opens the PR only if the push succeeds.
- The request page separates verified requester identity from agent-written
  fields (marked untrusted). For pushes, it shows incoming commits with diffs,
  displaced commits, the net diff, and banners for force updates, deletions,
  tags, and `.github/workflows/` changes. For PRs, issues, and comments, it
  shows rendered and raw Markdown plus any attachments.
- Approval is single-use and bound to a hash of the content shown. If the gate
  cannot record GitHub's response (for example after a timeout or crash), the
  request ends as `unknown` and is never retried automatically.
- You can edit agent-written text directly on the request page: titles, bodies,
  draft status on new PRs, merge commit titles and messages, and (on pushes)
  commit messages and changed text files. Approving applies edits to that
  request only. Because the gate never rewrites pushed commits, a push with
  commit or file edits can only be denied; denying sends your edits back as
  requested changes, with file changes available as a patch (`gh-gate patch
  <id>`). The revision page shows which requested changes the agent applied, and
  `wait` and `status` print edits as diffs.
- REST calls address repositories by numeric ID (`/repositories/{id}/...`).
  Pushes re-resolve the repository name right before pushing and abort if the ID
  changed.
- Agents authenticate with API keys managed on the API keys page. Each key
  represents one requester: its name appears in the UI, and its requests,
  reservations, and grants belong to it.
- Time-limited grants auto-approve matching requests from one API key on one
  repository ID, optionally restricted to a thread, project, or model. Create
  grants from any request page, on the Grants page, or by approving an agent's
  `gh-gate grant` request (which you can narrow before approving). A grant can
  combine any set of actions (pushes, creating/editing/drafting/merging PRs,
  creating/editing issues, comments), optionally scoped to one branch or one
  PR/issue number, with opt-ins for force pushes, deletions, `.github/workflows/`
  changes, tags, and PR base/state changes.

## Installation

The flake provides the package and NixOS modules:

```nix
{
  inputs.gh-gate.url = "github:langsjo/gh-gate";

  outputs = { nixpkgs, gh-gate, ... }: {
    # The host running the gate.
    nixosConfigurations.server = nixpkgs.lib.nixosSystem {
      modules = [
        gh-gate.nixosModules.server
        {
          services.gh-gate = {
            enable = true;
            uiListen = "127.0.0.1:8470";
            apiListen = "127.0.0.1:8471";
            trustedProxies = [ "127.0.0.1" ];
            tokenFile = "/run/secrets/gh-gate-token";
            uiUser = "owner";
            uiPasswordHashFile = "/run/secrets/gh-gate-password-hash";
            commitName = "Owner Name";
            commitEmail = "owner@example.com";
          };
        }
      ];
    };

    # Machines where agents run.
    nixosConfigurations.agent-host = nixpkgs.lib.nixosSystem {
      modules = [
        gh-gate.nixosModules.client
        {
          programs.gh-gate = {
            enable = true;
            url = "https://gate.example.net:8443";
            keyFile = "/run/secrets/gh-gate-key";
          };
        }
      ];
    };
  };
}
```

The client module wraps `gh-gate` with `--url` and `--key-file` set. Without
NixOS, build with `nix build github:langsjo/gh-gate` and pass those flags
yourself. Create one API key per agent on the API keys page; each token is shown
once.

Create the password hash file:

```sh
gh-gate-server hash-password > password-hash   # reads password from stdin
```

Use a fine-grained personal access token from your GitHub account scoped to the
repositories agents may act on, with read/write permissions for Contents, Pull
requests, Issues, and Workflows, and read permission for Metadata. The UI warns
you when GitHub reports the token expires within 14 days.

Secret options take file paths, so sops-nix, agenix, and plain files all work.
The module loads them as systemd credentials and runs the service as a dynamic
user with state in `/var/lib/gh-gate`.

## Configuration

Module options mirror the server flags (`gh-gate-server -h`). See
[`nix/server.nix`](nix/server.nix) for the full list. Defaults:

| Option | Default | Meaning |
| --- | --- | --- |
| `uiListen`, `apiListen` | `127.0.0.1:8470`, `127.0.0.1:8471` | plain HTTP listeners |
| `trustedProxies` | `[]` | proxies trusted for `X-Forwarded-For` |
| `requestExpiry` | `24h` | how long a pending request stays open |
| `reservationExpiry` | `1h` | how long a push reservation waits for upload |
| `maxPending` | `20` | max pending or reserved requests |
| `maxPackBytes` | 200 MiB | max git pack size per push |
| `maxAttachmentBytes` | 100 MiB | max total attachment size per request (images capped at 10 MB each, up to 50 files) |
| `retention` | `720h` | how long staging repos and attachments are kept after completion |
| `secureCookie` | `true` | set `Secure` on the session cookie |
| `tailscale.enable` | `false` | record caller tailnet node names alongside IPs |
| `github.apiUrl`, `github.uploadsUrl`, `github.gitUrl` | github.com URLs | override only for testing or GitHub Enterprise Server |

## Network and reverse proxy

- Agents need access to the agent API listener only; keep them off the UI
  listener. The agent API serves no HTML, ignores cookies (which are not
  port-scoped on a shared hostname), and rejects requests with browser `Origin`
  or `Sec-Fetch-Site` headers.
- Both listeners speak plain HTTP and expect a TLS-terminating reverse proxy.
  Keep `secureCookie = true` unless you reach the UI over plain HTTP on a
  trusted network.
- Caller IPs are recorded for reference and used for login rate limiting. By
  default, the gate uses the TCP peer address; when the peer is in
  `trustedProxies`, it uses the rightmost `X-Forwarded-For` entry outside
  `trustedProxies`. A trusted proxy must set or append the client IP (Caddy does
  this by default). Requests from a trusted proxy with a missing or malformed
  `X-Forwarded-For` header are rejected.
- The server needs outbound HTTPS access to `api.github.com`,
  `uploads.github.com`, and `github.com`.

Example Caddy configuration for the module defaults:

```
gate.example.net {
	reverse_proxy 127.0.0.1:8470
}

gate.example.net:8443 {
	reverse_proxy 127.0.0.1:8471
}
```

### Requester identity

Requesters authenticate with `Authorization: Bearer <key>`, and the server
stores only a hash of each key. Revoking a key immediately rejects further API
calls and revokes its grants. Pending requests from a revoked key stay visible
for review (flagged with a warning) and cannot match or create grants. Key names
are never reused.

With `tailscale.enable`, the gate queries the local `tailscaled` socket
(`tailscale.socket`, works with Tailscale and headscale) to show each caller's
tailnet node name next to its IP. The service needs read access to that socket.

## CLI

```
gh-gate --url URL [--key-file FILE] <command> [flags]
```

API key lookup order: `--key-file`, the file at `GH_GATE_KEY_FILE`, then
`GH_GATE_KEY`. During pushes, the key is passed to git via `git --config-env` so
it stays out of process arguments.

Request commands require `--thread`, `--project`, `--why`, and `--model`, and
accept `--revises <id>` and `--wait`:

```
push <owner/repo> <src>:<dst> [--force]       # ":<dst>" deletes; tags keep their tag object
pr create <owner/repo> [--base B] [--head H] [--push [--force]] --title T [--body B | --body-file F] [--draft] [--attach FILE[#alt]]...
                                              # --head: current branch, --base: default branch; --push pushes the head first
pr edit <owner/repo> <n> [--title T] [--body ... ] [--base B] [--close | --reopen] [--attach ...]
pr edit <owner/repo> <n> --draft | --ready
pr merge <owner/repo> <n> --method merge|squash|rebase [--commit-title T] [--commit-message M]
issue create <owner/repo> --title T [--body ...] [--attach ...]
issue edit <owner/repo> <n> --body ... [--attach ...]
comment <owner/repo> <n> --body ... [--attach ...]       # also: pr comment, issue comment
grant <kind> <target> --for DURATION [--allow-force] [--allow-delete] [--allow-workflows] [--allow-tags] [--allow-base-state]
      [--bind-thread] [--bind-project] [--bind-model]
grant <owner/repo> --allow ACTIONS --for DURATION [--branch B] [--number N]
      [--allow-force] [--allow-delete] [--allow-workflows] [--allow-tags] [--allow-base-state]
      [--bind-thread] [--bind-project] [--bind-model]
```

Grant actions: `push`, `pr-create`, `pr-edit`, `pr-draft`, `pr-merge`,
`issue-create`, `issue-edit`, `comment` (or `all`). Single-kind targets accept
`owner/repo[:branch]` for `push` and `owner/repo[#N]` for numbered actions.

Other commands: `wait <id>`, `status <id>`, `patch <id>` (requested file
changes from a denied push, for `git apply`), `cancel <id>`, `list` (your
pending requests).

`--attach` works like `gh --attach`: local links such as `![alt](./file.png)`
are rewritten to the uploaded asset URL, and unreferenced files are appended.
Supported formats: PNG, JPEG, GIF, WebP, SVG (10 MB each), MP4, MOV, WebM. Files
are uploaded only after approval; if an upload fails, nothing is posted.

Exit codes for `wait` and `--wait`:

| Code | Meaning |
| --- | --- |
| 0 | approved and done (prints URL or SHA; "approved by grant #N" if a grant applied) |
| 1 | denied (prints the denial reason) |
| 2 | approved, but GitHub refused (prints GitHub's error) |
| 3 | expired or cancelled |
| 4 | outcome unknown: the call may have reached GitHub, so check before resubmitting |
| 64 | usage error |
| 65 | request refused by the gate |
| 69 | gate unreachable |

## Instructions for agents

Paste this into the agent's instruction file and replace the commit identity:

```markdown
## Acting on the owner's GitHub account (gh-gate)

- Use `gh-gate` only when asked to act under the owner's GitHub account, never
  on your own initiative.
- Every request is approved or denied in the gate, so you do not need separate
  approval in chat before submitting.
- Set `--thread`, `--project`, `--why`, and `--model` accurately.
- Author and commit pushed commits as `Owner Name <owner@example.com>`. The gate
  rejects other identities and prints the command to fix them.
- Wait for the outcome with `gh-gate wait <id>` (or `--wait`) and report it.
  Exit 4 means the outcome is unknown: check GitHub before resubmitting.
- After a denial, read the reason, make the requested changes, and resubmit with
  `--revises <id>`. Never resubmit unchanged requests.
- If the owner edited your text, the output shows a diff. After approval, update
  any local copies to match. After denial, apply the exact requested changes
  before resubmitting: reword commits as shown and apply file patches with
  `gh-gate patch <id> | git apply`.
```

## Development

```sh
nix develop            # Go, git, gopls
go test ./...          # integration tests against local repositories and a fake GitHub
nix flake check        # package build with tests, and the NixOS VM test
```

The live test exercises the real GitHub API against a sandbox repository and is
skipped unless configured. It creates and cleans up branches, a PR, an issue,
comments, and an attachment:

```sh
GH_GATE_LIVE_TOKEN_FILE=/path/to/token GH_GATE_LIVE_REPO=owner/sandbox \
  go test ./internal/server -run '^TestLive$' -v
```

## License

MIT
