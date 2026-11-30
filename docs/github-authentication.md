# GitHub authentication

Only the **controller** (or a standalone instance) talks to GitHub with credentials.
Remote agents never receive them: they get only a short-lived, single-use JIT runner
configuration for the one runner they are asked to start.

Baremetal supports GitHub.com only. Two mechanisms are supported:

| | Personal access token (PAT) | GitHub App |
|---|---|---|
| Effort | minutes | more setup, but better for teams |
| Scope of power | everything the token's owner can do in the granted scope | only the permissions you grant to the app installation |
| Rotation | you rotate it | the app mints short-lived installation tokens itself |
| Config | `github.auth.type: pat` (default) | `github.auth.type: app` |

GitHub App creation and installation **cannot always be fully automated**: they need an
interactive step in a browser by someone with admin rights on the repository or
organization. `baremetal init` therefore asks you to do that step when needed; it does not
pretend otherwise.

## What the permissions are for

For each scale set the controller must (1) obtain a runner registration token for the
repository or organization, (2) exchange it for access to the Actions runner scale set
service, (3) create/read the scale set, (4) open message sessions, and (5) generate JIT
runner configurations. Step 1 is what needs administrative rights on the target.

GitHub's documentation for registration tokens is authoritative; at the time of writing:

| Target | Classic PAT | Fine-grained PAT / GitHub App |
|---|---|---|
| Repository (`https://github.com/OWNER/REPO`) | `repo` | repository permission **Administration: read and write** |
| Organization (`https://github.com/ORG`) | `admin:org` | organization permission **Self-hosted runners: read and write** |

Prefer a **fine-grained PAT** restricted to the one test repository, or a GitHub App
installed only on the repositories you serve. `baremetal init` and `baremetal doctor`
make read-only calls to verify the credential can see the scale set endpoints and tell
you what is missing (HTTP 401/403/404 usually mean wrong scope, wrong owner or a token that
cannot see the repository). Doctor creates nothing.

> The permission table above reflects GitHub's documented requirements when this was
> written and was **not** re-verified against a live token during development (see
> [testing.md](testing.md)). If GitHub changes them, follow GitHub's current REST
> documentation for "Create a registration token".

## Where credentials live

Never in `config.yaml`. The configuration only names a source:

```yaml
github:
  auth:
    type: pat
    token_env: BAREMETAL_GITHUB_TOKEN          # checked first
    token_file: ~/.../Baremetal/secrets/github-token   # fallback, must be mode 0600
```

* The token file is created with mode `0600` in a `0700` directory; on Unix a file that is
  readable by group/other is **refused** with a `chmod 600` hint.
* Environment variables are convenient for CI-style use but are visible to other
  processes of the same user; prefer the file for services.
* Credentials are registered with the log redactor, and token-shaped strings
  (`ghp_…`, `github_pat_…`, `ghs_…`, bearer tokens, JWTs, PEM private keys, long
  base64 blobs such as JIT configs) are scrubbed from logs, errors and diagnostics.
* A GitHub App private key is read from `github.auth.app.private_key_file`, same rules.

## Setting up a PAT

`baremetal init` prints a link that opens GitHub's fine-grained token form already filled in: resource owner,
a generic description, a 366-day expiry (an organization policy may impose less) and the single permission needed
(`organization_self_hosted_runners=write` for an organization, `administration=write` for a repository, where you
still pick the repository under "Repository access"). The name is left empty for you to choose. It uses the URL parameters GitHub documents for fine-grained
tokens; classic tokens have no documented equivalent.

1. GitHub → Settings → Developer settings → Personal access tokens → **Fine-grained tokens**
   → Generate. Resource owner: the owner of the target. Repository access: only the target
   repository. Permissions: Repository → **Administration: Read and write**
   (organization targets: Organization → **Self-hosted runners: Read and write**).
2. Run `baremetal init --github https://github.com/OWNER/REPO` and paste the token when asked (input is not
   echoed), or provide it non-interactively: `--token-file PATH` (the file is **referenced**, not copied) or
   `--token-env NAME` (read from the environment at runtime), with `--yes` to fail instead of prompting. GitHub App
   credentials: `--app-client-id`, `--app-installation-id`, `--app-private-key-file`.
3. If you already use the `gh` CLI, `init` can offer to use `gh auth token`; it asks first
   and stores a copy in the restricted token file. Note that a `gh` login token carries
   whatever scopes you granted `gh`, which is usually broader than needed.

## Setting up a GitHub App

1. Create an app (Settings → Developer settings → GitHub Apps) with the permissions above.
   Generate a private key (PEM) and note the **Client ID**.
2. Install it on the repository/organization and note the **installation ID** (the number
   at the end of the installation URL).
3. Put the key in a `0600` file and configure:

```yaml
github:
  auth:
    type: app
    app:
      client_id: Iv1.xxxxxxxx
      installation_id: 12345678
      private_key_file: /path/to/key.pem
```

## Repository versus organization scope

* `github.url: https://github.com/OWNER/REPO` registers **repository-level** scale sets:
  only that repository's workflows can use the runners. This is what `init` chooses
  when you give it a repository URL; it never silently widens to the organization.
* `github.url: https://github.com/ORG` registers **organization-level** scale sets,
  available to repositories the runner group allows. Restrict the runner group's
  repository access; on a non-isolated executor any allowed repository can run code on your
  machines (including public ones).

## Several organizations

With [`targets`](configuration.md#targets---several-organizations-or-repositories-on-the-same-machines), one
controller registers runners in several organizations. Each target uses its own credentials or inherits
`github.auth`:

| Credentials | One for all organizations? |
|---|---|
| Classic PAT with `admin:org` | Yes, if its owner administers every organization: leave the targets' `auth` empty. |
| Fine-grained PAT | No: a fine-grained token has a single resource owner. One token per organization (`init --add --token-file`). |
| GitHub App | One App can be installed on every organization, but each installation has its own ID: give each target an `auth` block with that organization's `installation_id` (same `client_id` and key). |

`baremetal init --add --github https://github.com/ORG` first tries the default token, and stops with a clear
message if GitHub rejects it for that organization. Tokens it stores for an additional target go to their own
file (`secrets/github-token-<name>`), never over the shared one. `baremetal doctor` checks every target.

## Public repositories

`init` checks the repository's visibility (PAT only; with GitHub App auth it cannot and warns
instead). A **public** repository on a `native` or `user` pool is refused unless you
acknowledge the risk (`security.allow_native_on_public_repo: true`). Read
[SECURITY.md](../SECURITY.md#public-repositories) for the recommended GitHub settings.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| exit code `4` / "github authentication failed" | missing/expired token, wrong scope, token cannot see the repository |
| 404 on scale set calls | the token's owner has no admin rights on the target, or the URL is wrong |
| "refusing to run workflows from a PUBLIC repository" | see Public repositories |
| `secret file permissions are too open` | `chmod 600 <file>` |

More in [troubleshooting.md](troubleshooting.md).
