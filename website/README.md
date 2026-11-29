# baremetal.tools website

A single static page (`index.html`, `style.css`), no framework and no build step. It is independent of the
controller. `.github/workflows/pages.yml` publishes this directory plus `scripts/install.sh` and
`scripts/install.ps1` (served as `/install.sh` and `/install.ps1`) to GitHub Pages on every push to `main`
that touches them. This README is **not** published.

Preview locally: `python3 -m http.server -d website 8000`, or open `index.html`.

## Cloudflare Pages (Git integration)

Cloudflare builds and deploys on every push, so no CI workflow is needed. Create a Pages project from this
repository with:

| Setting | Value |
|---|---|
| Production branch | `main` |
| Framework preset | `None` |
| Build command | `sh scripts/build-site.sh` |
| Build output directory | `website/dist` |
| Root directory | *(empty, the repository root; the build reads `scripts/`)* |

Then add the custom domain `baremetal.tools` in the project's *Custom domains* tab. `website/_headers` sets the
content type and cache headers for the installers. Check with `curl -fsSL https://baremetal.tools/install.sh | head -3`.
If you use Cloudflare Pages, the GitHub Pages workflow and the DNS section below are not needed.

## Connecting the custom domain (GitHub Pages alternative)

Nothing here assumes DNS, certificates or repository settings are already configured. Do these once:

1. **Enable Pages with GitHub Actions as the source.** Repository → Settings → Pages → *Build and deployment* →
   Source: **GitHub Actions**. Run the *Pages* workflow (push to `main` or *Run workflow*).
2. **Set the custom domain.** Settings → Pages → *Custom domain* → `baremetal.tools` → Save. (`website/CNAME`
   already contains `baremetal.tools`; with the Actions source GitHub reads the domain from the setting.)
3. **Create DNS records at your registrar** (verify the values against GitHub's current documentation
   *Managing a custom domain for your GitHub Pages site* before relying on them):

   | Name | Type | Value |
   |---|---|---|
   | `baremetal.tools` (apex) | `A` | `185.199.108.153`, `185.199.109.153`, `185.199.110.153`, `185.199.111.153` |
   | `baremetal.tools` (apex) | `AAAA` | `2606:50c0:8000::153`, `2606:50c0:8001::153`, `2606:50c0:8002::153`, `2606:50c0:8003::153` |
   | `www` | `CNAME` | `euskadi31.github.io` |

   Do not use wildcard DNS records. Consider verifying the domain in your GitHub account settings to prevent takeover.
4. **Wait for DNS**, then Settings → Pages shows a green check; GitHub issues the TLS certificate automatically
   (this can take up to an hour). Tick **Enforce HTTPS**.
5. Check: `curl -fsSL https://baremetal.tools/install.sh | head -3`.

Until DNS is connected the site is available at `https://euskadi31.github.io/baremetal/` (links to `/install.sh`
assume the custom domain; use the repository's `scripts/` or GitHub Releases in the meantime).
