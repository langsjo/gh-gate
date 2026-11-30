# gh-gate

> [!WARNING]
> this is vibe coded slop


gh-gate lets AI agents ask for GitHub actions to be performed with one person's
account (the owner), without giving them the owner's credentials. Agents run
under a separate account and submit requests to the gate; the owner approves or
denies each request in a password-protected web UI, or lets matching requests
through with a time-limited grant. Only approved requests reach GitHub, using
the owner's token held by the gate.

Supported actions: pushes (branches, tags, deletions), PR create/edit/merge,
draft and ready-for-review, issue create/edit, comments on PRs and issues, and
image/video attachments in bodies.

Components:

- `gh-gate-server`: the service, with two listeners: the approval UI and the agent API.
- `gh-gate`: the agent-side CLI.
- `nixosModules.server` and `nixosModules.client`.

## How it works

- Every command creates a request and returns its id; `gh-gate wait <id>` (or
  `--wait`) blocks until the outcome. Nothing is written to GitHub before
  approval. Requests expire after 24 hours by default and survive restarts.
- Pushes are store-and-forward. The CLI reserves a request, then runs
  `git push <gate>/r/<id>/<owner>/<repo>.git <sha>:refs/gh-gate/<id>`, which
  leaves nothing behind in the agent's repository. Each reservation has its own
  receive repository that advertises only the destination's current tip and
  the newest of the pushed commit's first-parent ancestors that GitHub already
  has (sent by the CLI), so uploads carry only what GitHub lacks. A
  pre-receive hook accepts one creation of the reserved ref, refuses commits
  whose author or committer differ from the configured identity, and, without
  `--force`, refuses anything that is not a fast-forward of the current tip.
  On approval the gate pushes the exact object with
  `--force-with-lease=<ref>:<tip shown at request time>`.
- `pr create --push` pushes the head branch the same way and creates the PR
  from it under one approval. The request page shows the push
  and the PR; on approval the gate pushes first and creates the PR only if the
  push succeeded.
- The request page shows the trusted requester identity, the agent-written
  fields (marked untrusted), and the payload: incoming commits with diffs,
  displaced commits, the net diff, and banners for force updates, deletions,
  tags and `.github/workflows/` changes; rendered and raw bodies; attachments.
- Approval is single-use and bound to the content shown. If the gate cannot
  record GitHub's answer (timeout, crash), the request ends as `unknown` and is
  never retried automatically.
- The owner can edit the agent-written text on the request page: titles and
  bodies of PRs, issues and comments, whether a new PR is a draft, merge commit
  titles and messages, and, on pushes, commit messages and the content of
  changed text files. Approving
  applies the edits to that request only; the gate does not rewrite pushed
  commits, so a push with edits can only be denied. Denying sends the edits to
  the agent as requested changes, file changes as a patch (`gh-gate patch
  <id>`), and the revision's page shows which of them it made. `wait` and
  `status` print edits as diffs from the submitted text.
- REST calls address repositories by id (`/repositories/{id}/...`). Pushes
  re-resolve the name to the stored id right before pushing.
- Agents authenticate with API keys, created and revoked on the UI's API keys
  page. Each key is one requester: requests, reservations and grants belong to
  it, and the UI shows the key's name.
- Grants are created on a request page ("Approve and allow similar"), on the
  grants page, or by agents (`gh-gate grant`, which the owner may narrow before
  approving). Kinds: pushes to one branch, comments on one PR or issue,
  title/body edits of one PR or issue, creating PRs, creating issues. Each grant
  is bound to one API key and repository id, optionally also to the
  agent-written thread, project or model, and expires. Push grants
  cover fast-forwards without workflow changes unless force, deletion or
  workflow changes are opted in. A `pr create` that pushes its head runs
  under grants only when a PR-creation grant and a push grant for the head
  branch both match.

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

The client module installs `gh-gate` with `--url` and `--key-file` set.
Without NixOS, build with `nix build github:langsjo/gh-gate` and pass them
yourself. Create a key per agent on the UI's API keys page; the token is shown
once.

Create the password hash file:

```sh
gh-gate-server hash-password > password-hash   # reads the password from stdin
```

The token is a fine-grained personal access token of the owner account with
access to the repositories agents may act on, and these repository
permissions: Contents, Pull requests, Issues and Workflows read/write; Metadata
read. The UI shows a banner when GitHub reports that the token expires within
14 days.

Secrets are file paths, so sops-nix, agenix or plain files work. The module
passes them to the service as systemd credentials and runs it as a dynamic user
with state in `/var/lib/gh-gate`.

## Configuration

The module options mirror the server flags (`gh-gate-server -h`). See
[`nix/server.nix`](nix/server.nix) for all options. Defaults:

| Option | Default | Meaning |
| --- | --- | --- |
| `uiListen`, `apiListen` | `127.0.0.1:8470`, `127.0.0.1:8471` | listeners (plain HTTP) |
| `trustedProxies` | `[]` | peers whose `X-Forwarded-For` is used |
| `requestExpiry` | `24h` | time a request waits for a decision |
| `reservationExpiry` | `1h` | time a push reservation waits for its upload |
| `maxPending` | `20` | requests waiting for a decision or upload |
| `maxPackBytes` | 200 MiB | pack size per push |
| `maxAttachmentBytes` | 100 MiB | attachments per request (images are also capped at 10 MB each, up to 50 files) |
| `retention` | `720h` | how long staging repositories and attachment files are kept after a request is final |
| `secureCookie` | `true` | `Secure` flag on the session cookie |
| `tailscale.enable` | `false` | record callers' tailnet node names next to their IPs |
| `github.apiUrl`, `github.uploadsUrl`, `github.gitUrl` | github.com URLs | change only for testing or GHES-like setups |

## Network and reverse proxy

- Agents must be able to reach the agent API listener and must not be able to
  reach the UI listener. The agent API serves no HTML, ignores cookies (which
  are not port-scoped when both listeners share a hostname) and refuses
  requests carrying browser `Origin` or `Sec-Fetch-Site` headers.
- Both listeners speak plain HTTP and are meant to sit behind a reverse proxy
  that terminates TLS. Keep `secureCookie = true` unless the UI is reached over
  plain HTTP on a trusted network.
- The caller IP, recorded for information and used for login rate limits, is
  the TCP peer, unless the peer is in `trustedProxies`; then it
  is the right-most `X-Forwarded-For` entry that is not a trusted proxy. A
  trusted proxy must replace the header or append the address it received the
  connection from (Caddy's default does). Requests from a trusted proxy with a
  missing or malformed `X-Forwarded-For` are rejected.
- The gate reaches `api.github.com`, `uploads.github.com` and `github.com`.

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

The requester is the API key sent as `Authorization: Bearer <key>`. Only a
hash of each key is stored. Revoking a key refuses it at once and revokes its
grants. Its pending requests stay for the owner to decide; they are flagged,
no grant applies to them, and approving them cannot create one. Key names are
never reused. With
`tailscale.enable`, the gate also asks the local tailscaled (Tailscale or
headscale) which node the caller's IP belongs to and shows the node name next
to the IP. The service then needs read access to the tailscaled socket
(`tailscale.socket`).

## CLI

```
gh-gate --url URL [--key-file FILE] <command> [flags]
```

The API key comes from `--key-file`, else the file named by
`GH_GATE_KEY_FILE`, else `GH_GATE_KEY`. For pushes it is passed to git as an
HTTP header with `git --config-env`, so it does not appear in process
arguments.

Commands that create a request require `--thread`, `--project`, `--why` and
`--model`, and accept `--revises <id>` and `--wait`:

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
grant <kind> <target> --for DURATION [--allow-force] [--allow-delete] [--allow-workflows]
      [--bind-thread] [--bind-project] [--bind-model]
```

Grant targets: `push owner/repo:branch`, `comment owner/repo#N`,
`edit owner/repo#N`, `pr-create owner/repo`, `issue-create owner/repo`.

Other commands: `wait <id>`, `status <id>`, `patch <id>` (requested file
changes of a denied push, for `git apply`), `cancel <id>`, `list` (your pending
requests).

`--attach` follows `gh --attach`: references such as `![alt](./file.png)` in the
body are pointed at the uploaded file, and unreferenced files are appended.
Supported: PNG, JPEG, GIF, WebP, SVG (10 MB each), MP4, MOV, WebM. Files are
uploaded to GitHub only after approval; if any upload fails, nothing is posted.

Exit codes of `wait` and `--wait`:

| Code | Meaning |
| --- | --- |
| 0 | approved and done (prints URL or SHA; "approved by grant #N" when a grant applied) |
| 1 | denied (prints the owner's reason) |
| 2 | approved, but GitHub refused (prints GitHub's error) |
| 3 | expired or cancelled |
| 4 | outcome unknown: the call may have reached GitHub; check before resubmitting |
| 64 | usage error |
| 65 | the gate refused to create the request |
| 69 | the gate could not be reached |

## Instructions for agents

Paste into the agent's instruction file and adjust the identity:

```markdown
## Acting on the owner's GitHub account (gh-gate)

- Use `gh-gate` only when the human asked for something to be done under the
  owner's GitHub account. Do not use it on your own initiative.
- The owner approves or denies every request in the gate. That approval is the
  per-action approval for the action; you do not need to ask again in chat.
- Fill `--thread`, `--project`, `--why` and `--model` truthfully: the thread you
  are working in, the project, why the action is needed, and your model.
- Commits you push must be authored and committed as `Owner Name
  <owner@example.com>`; the gate refuses others and prints how to fix them.
- After submitting, wait with `gh-gate wait <id>` (or pass `--wait`) and report
  the outcome. Exit 4 means the outcome is unknown: check GitHub before
  resubmitting.
- After a deny, read the reason, change what it asks for, and submit a new
  request with `--revises <id>`. Do not resubmit unchanged requests.
- If the owner edited the text, the output shows the diff. After an approval,
  bring local copies of that text in line with it. After a deny, make the
  requested changes exactly before resubmitting: reword commits as shown and
  apply file changes with `gh-gate patch <id> | git apply`.
```

## Development

```sh
nix develop            # Go, git, gopls
go test ./...          # integration tests against local repositories and a fake GitHub
nix flake check        # package build with tests, and the NixOS VM test
```

The live check runs the real GitHub path against a sandbox repository and is
skipped unless configured. It creates branches, a PR, an issue, comments and an
upload, and cleans them up:

```sh
GH_GATE_LIVE_TOKEN_FILE=/path/to/token GH_GATE_LIVE_REPO=owner/sandbox \
  go test ./internal/server -run '^TestLive$' -v
```

## License

MIT
