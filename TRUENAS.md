# Running this fork on TrueNAS

This fork builds its own Docker images on GitHub Actions and publishes them to
GitHub Container Registry (GHCR). TrueNAS pulls those images; nothing is built
on the NAS.

## What gets built, and when

| You do | Workflow | Result |
| --- | --- | --- |
| Push to `main` | `fork-images.yml` | `ghcr.io/kjohnson2719/multica-{backend,web,collab}:main` and `:sha-<commit>` (linux/amd64) |
| Push a tag `vX.Y.Z` | `release.yml` (upstream, unchanged) | Go tests + `govulncheck`, then multi-arch images tagged `vX.Y.Z` and `latest` |
| (after that succeeds) | `fork-release.yml` | GitHub Release with CLI binaries, checksums, changelog and the image names |

A tag with a suffix (`v1.2.0-rc.1`) gets images and a pre-release, but does
not move `latest`.

Pushes that only touch Markdown or `docs/` skip the `main` image build. To
rebuild by hand (or to build arm64 as well), run **Actions → Fork images → Run
workflow** and set platforms to `linux/amd64,linux/arm64`.

### Cutting a release

```bash
git checkout main && git pull
git tag v1.0.0
git push origin v1.0.0     # push the one tag, never `git push --tags`
```

`git push --tags` would also push any upstream tags you have fetched and start
a release for each of them.

## One-time GitHub setup

1. **Enable Actions on the fork.** Open the repository's **Actions** tab. If
   GitHub shows "Workflows aren't being run on this forked repository", click
   **I understand my workflows, go ahead and enable them**.
2. **Make the packages public** (after the first image build). GitHub creates
   new GHCR packages as private. Go to your profile → **Packages** →
   `multica-backend` → **Package settings** → **Change visibility** → Public.
   Repeat for `multica-web` and `multica-collab`. Alternatively keep them
   private and give TrueNAS a registry login (Apps → Configuration → Manage
   Container Images / Docker registry credentials) with a personal access token
   that has only `read:packages`.

## TrueNAS setup (SCALE 24.10+, Docker-based apps)

1. Create a dataset for the app, for example `/mnt/tank/apps/multica`, and
   clone this repository into it (from the TrueNAS shell):

   ```bash
   git clone https://github.com/kjohnson2719/multica.git /mnt/tank/apps/multica
   ```

   Only the compose files and `.env` are used; the images come from GHCR.

2. Create `/mnt/tank/apps/multica/.env` from `.env.example` and set at least:

   ```bash
   JWT_SECRET=<output of: openssl rand -hex 32>
   POSTGRES_PASSWORD=<a strong password>
   MULTICA_BIND_IP=<the NAS LAN IP, e.g. 192.168.1.50>
   MULTICA_IMAGE_TAG=latest      # or: main (newest commit), v1.0.0 (pinned)
   FRONTEND_ORIGIN=http://<NAS LAN IP>:3000
   ```

   See [SELF_HOSTING.md](SELF_HOSTING.md) for the remaining settings (email,
   storage, the optional collab service, and so on).

3. In TrueNAS go to **Apps → Discover Apps → ⋮ → Install via YAML**, name the
   app `multica`, and paste:

   ```yaml
   include:
     - path:
         - /mnt/tank/apps/multica/docker-compose.selfhost.yml
         - /mnt/tank/apps/multica/docker-compose.truenas.yml
       project_directory: /mnt/tank/apps/multica
       env_file: /mnt/tank/apps/multica/.env
   ```

4. Open `http://<NAS LAN IP>:3000`.

[`docker-compose.truenas.yml`](docker-compose.truenas.yml) swaps in this fork's
images and publishes ports 3000/8080 on `MULTICA_BIND_IP` instead of
`127.0.0.1`. It needs Docker Compose 2.24 or newer. Keep these ports on your
LAN. For access from outside, put a TLS reverse proxy (Caddy, Nginx Proxy
Manager, Cloudflare Tunnel) in front instead of forwarding the ports.

## Updating the NAS

Tags like `main` and `latest` move, but TrueNAS does not pull new images by
itself. After a new build, pull and restart from the TrueNAS shell:

```bash
cd /mnt/tank/apps/multica && git pull   # picks up compose-file changes
sudo docker pull ghcr.io/kjohnson2719/multica-backend:latest
sudo docker pull ghcr.io/kjohnson2719/multica-web:latest
sudo docker pull ghcr.io/kjohnson2719/multica-collab:latest
```

Then **Apps → multica → Restart** (or Stop/Start). Use the same tag as
`MULTICA_IMAGE_TAG`. To roll back, set `MULTICA_IMAGE_TAG` to an older
`vX.Y.Z` or `sha-<commit>` and restart.

## Pulling in upstream changes

Use **Sync fork** on the GitHub repository page, or locally:

```bash
git fetch upstream
git merge upstream/main
git push origin main
```

The push to `main` builds new `:main` images. Tag a release when you want
`latest` to move.
