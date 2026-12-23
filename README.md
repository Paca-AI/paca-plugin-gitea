# com.paca.gitea

Gitea and Forgejo provider for Paca's platform-neutral Git integration (`gitprovider.v1`, see `docs/plugins/git-provider-spi.md` in the Paca repository). One plugin serves both, including Codeberg and self-hosted instances.

Paca core owns repositories, project links, identities, pull requests, triggers, agent runs and audit. This plugin only adapts Gitea and Forgejo to the provider SPI: access-token identities, repository listing, git and API credentials, webhooks, and the pull request, issue, branch and CI operations.

> [!NOTE]
> Tested on Codeberg (Forgejo 17). Not yet tested on a Gitea server. See [What has been tested](#what-has-been-tested).

| | |
|---|---|
| **Plugin ID** | `com.paca.gitea` |
| **Version** | `0.1.0` |
| **Minimum Paca version** | `minCoreVersion` **v0.20.0** |
| **SPI** | `gitprovider.v1` |

> [!IMPORTANT]
> Paca gives `ENCRYPTION_KEY` only to plugins on its allowlist, and this plugin is
> not on the default one. Set this on the Paca API (it replaces the default, so
> keep the other entries):
>
> ```
> PLUGINS_ENCRYPTION_KEY_ALLOWLIST=com.paca.github,com.paca.gitlab,com.paca.smtp,com.paca.webhook,com.paca.gitea
> ```

## Server versions

The two forges share most of REST API v1 but have diverged. The plugin asks the server which it is (`GET /api/v1/version`) when it matters.

| Feature | Gitea | Forgejo |
|---|---|---|
| CI events and the CI-failure trigger | 1.23+ (`status` webhook: Actions and external CI) | 12+ (`action_run_*` webhooks: **Actions only**) |
| CI check list | yes (commit statuses) | yes (commit statuses) |
| Job logs and re-runs | 1.26+ | 17+ |
| Resolving review threads | 1.26+ | not available |
| Replying to a review thread | 1.27+ native; older: a new comment on the same line | native |

Where a server lacks a call, the operation answers `unsupported` with the reason. Capabilities are declared once for the whole plugin, so Paca still offers these actions on such servers.

## Setting it up

1. **Create an account for the agents** (recommended): a normal user such as `paca-bot`. Neither forge has bot accounts or project tokens.
2. **Give it the Administrator role** on each repository (or the organization team that owns them). Paca needs it to register the webhook and to check other users' permissions, which decides who may trigger agents.
3. **Create a token** as that account: *Settings → Applications*, scopes `write:repository`, `write:issue`, `read:user`. Add `read:organization` if pull requests should reuse organization labels. A second, `read:repository` token is optional and is used for read-only git access.
4. In Paca, open **Settings → Git → Connections**, add **Gitea / Forgejo**, enter the host (`codeberg.org`, `gitea.com` or yours) and paste the token.
5. Link repositories. Paca registers a webhook on each, and removes it when the last link goes.

An agent can have its own identity (its own user) from the agent's Git tab, set up the same way.

## Self-hosted instances

Plugin outbound calls are limited to the hosts in `allowedOutboundDomains` in `plugin.json`, which ships with `codeberg.org` and `gitea.com`.

1. Add your host, for example `["codeberg.org", "gitea.com", "git.example.com"]`.
2. Install (or install again) the plugin with that `plugin.json`: the list is read from the installed manifest.
3. Set up the connection.

Limits to check:

- **Paca refuses private-network addresses**, even for listed hosts: an instance reachable only on a LAN or VPN (`10.x`, `192.168.x`, …) does not work. See [Paca-AI/paca#656](https://github.com/Paca-AI/paca/issues/656).
- HTTPS only, and the certificate must be trusted by the Paca API container.
- Instances served under a sub-path (`https://example.com/gitea/`) are not supported.
- **Forge → Paca:** Gitea and Forgejo by default do not deliver webhooks to private addresses. If Paca is on your network, add its host to `ALLOWED_HOST_LIST` in the `[webhook]` section of the server's `app.ini`.

## Behaviour

| Area | Behaviour |
|---|---|
| Credentials | Static: the stored token, with the account's user name. A write credential is refused without push access. Core never hands these to an agent. |
| Repositories | The repositories the account owns or collaborates on. Clone and web URLs are built from the connection's host, not the server's `ROOT_URL`. |
| Webhooks | HMAC-SHA256 signature. Pull requests, reviews, comments, issues, labels, assignments, review requests, CI results, branch pushes and deletions. |
| Addressing | `@<user name>` of the connection's account, a review request from it, or assigning it. |
| Reviews | Native: inline comments and verdict are submitted together. Submitted reviews can be listed, and review events carry the verdict and the reviewed commit. |
| Status | A commit status named `Paca / <agent>`, updated in place. A cancelled run shows as *warning*. |
| Drafts | The `WIP:` / `[WIP]` title prefix. |
| Triggers | `mention`, `label`, `review_request`, `assignment`, `ci_failure`, `own_cr_feedback`, `auto_review`. |
| CI config globs | `.gitea/workflows/**`, `.forgejo/workflows/**`, `.github/workflows/**`, `.woodpecker.yml`, `.woodpecker.yaml`, `.woodpecker/**`. |

## Limits to know about

- **Labels and assignees:** webhooks list only the current ones, so the plugin reads the issue's timeline to see what was added. If that read fails the event is dropped rather than guessed.
- **Reviews:** the review webhook carries neither the reviewed commit nor the inline comments, so the review is read back through the API. If that fails, the event has no commit.
- **Dismissing a review** sends no webhook; a listed review then shows as *dismissed*.
- **Review threads** are rebuilt from review comments on the same line; neither API has a thread object.
- **External CI on Forgejo** (for example Woodpecker) sends no webhook, so it does not trigger agents. It still shows in the check list.
- A commit status posted with the connection's own token is ignored as a CI event, so agents cannot trigger themselves.
- **Webhook secret:** neither forge changes a hook's secret on update. If Paca's hook was edited by hand and events fail verification, delete the hook on the server and press *Try again* in Paca.
- If your server changed `WORK_IN_PROGRESS_PREFIXES`, drafts are not recognised or set correctly.
- Code search, reactions and access grants are not available.
- Removing a connection forgets the tokens in Paca; revoke them on the server too.

## What has been tested

Against Codeberg (Forgejo 17), with a private repository:

- Connecting with a token, linking and unlinking a repository, webhook registration, delivery and removal.
- Creating a branch from a task; opening a pull request (also as a draft), editing its title, squash merging; linking a pull request to its task by ID.
- Reading pull requests, changed files, diff, reviews, review threads, comments, issues and files; the list of checks.
- Commenting, reviewing with an inline comment, replying to a thread, adding labels and assignees.
- Git read and write credentials are issued.
- Resolving threads and code search answer that they are not supported.

Not yet tested on a live server:

- **Gitea** (any version) and self-hosted instances. The automated tests cover both forges with a fake server.
- Agent triggers. Events made by the connection's own account are ignored, so this needs a second account.
- Approving, requesting changes and requesting reviewers, which also need a second account.
- CI results, job logs, re-runs and the CI-failure trigger: the test job never got a runner.
- Merge and rebase merge methods, agent status on a commit, issue events.

## Development

```bash
cd backend
go vet ./... && go test -race ./...
tinygo build -target=wasip1 -buildmode=c-shared -o backend.wasm .
```

`conformance_test.go` runs the SDK's provider conformance suite against the fake forge in `fake_test.go`, once as Gitea and once as Forgejo.

To install into a local development Paca instance, use Paca's development script:

```bash
./scripts/install-local-plugin.sh /path/to/paca-plugin-gitea \
  --paca-dir /path/to/paca \
  --api-url http://localhost:3000 \
  --api-key "$API_KEY"
```

The only configuration key is `ENCRYPTION_KEY`: 64 hex characters, used to encrypt tokens and webhook secrets (AES-256-GCM).

## License

Apache License 2.0, see [LICENSE](LICENSE).
