# nix-cache

A Nix binary cache hosted in GitHub Releases. On NixOS, enable the module to
run the proxy and configure Nix automatically. You do not need to run the
publishing workflow to use the existing cache.

## Use this cache

Add the flake as an input and import its NixOS module:

```nix
{
  inputs.nix-cache.url = "github:divyam234/nix-cache";

  outputs = { nixpkgs, nix-cache, ... }: {
    nixosConfigurations.my-host = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        nix-cache.nixosModules.default
        ({ ... }: {
          services.nix-cache.enable = true;
        })
        ./configuration.nix
      ];
    };
  };
}
```

The module starts `nix-cache` on `127.0.0.1:7745` and adds that URL and
this cache's public key to Nix's settings. To change the local port or how
often the proxy checks for a new index:

```nix
services.nix-cache.port = 7750;
services.nix-cache.refreshInterval = "15m";
services.nix-cache.repository = "my-user/my-cache";
services.nix-cache.publicKey = "my-cache-1:YOUR_PUBLIC_KEY";
```

The port is used in both the systemd service and the Nix substituter. The
refresh interval defaults to `1h` and uses Go duration syntax (for example,
`30m` or `2h`). The repository and public key default to this cache's values.
Set both options when using a different cache; release URLs are derived from
the repository.

### Run it without the module

You need Nix with flakes enabled and network access to GitHub Releases. Start
the proxy in a terminal (keep it running while you build):

```sh
nix run github:divyam234/nix-cache -- serve \
  --index-url https://github.com/divyam234/nix-cache/releases/latest/download/index.json \
  --index-cache "$HOME/.cache/nix-cache/index.json" \
  --asset-url-prefix https://github.com/divyam234/nix-cache/releases/download/ \
  --public-key 'nix-cache-1:833kjCWb6yhgpaUIez65hOJBJUZDkns+ybXW/WJMsYI='
```

The proxy listens on `127.0.0.1:7745` by default. In another terminal, use it
for a build:

```sh
nix build .#your-package \
  --option extra-substituters http://127.0.0.1:7745 \
  --option extra-trusted-public-keys 'nix-cache-1:833kjCWb6yhgpaUIez65hOJBJUZDkns+ybXW/WJMsYI='
```

Replace `.#your-package` with your own installable. This cache only contains
the closures published by this repository; it is not a general-purpose mirror
of `cache.nixos.org`. An empty cache hit rate for unrelated packages is normal.
If your Nix installation restricts substituter settings to trusted users,
configure the URL and public key in your Nix daemon configuration instead.

The proxy saves the last valid index at `--index-cache` and can use it when
GitHub is temporarily unavailable. NAR data is streamed from release assets,
not cached locally. Stop the proxy with Ctrl-C.

### Refresh the running proxy

The proxy refreshes its index hourly by default. To fetch the latest index now,
without restarting the service:

```sh
curl --fail-with-body -X POST http://127.0.0.1:7745/-/refresh
```

On success, the response is JSON with `sha256` (the downloaded index's content
hash), `generated_at` (the index's publication timestamp), and `paths` (the number
of indexed store paths). An unchanged index is still a successful refresh.
The endpoint returns an error if downloading, validating, or saving the new
index fails, and keeps the previous working index. It does not clear Nix's own
client-side caches or change the published release.

## Publish your own cache

Forking this repository is **not** enough to publish a working cache: the
workflow checks out `divyam234/dotfiles`. To adapt it:

1. In `.github/workflows/publish.yml`, change the dotfiles checkout repository
   in both the discovery and build jobs. The workflow discovers all
   `nixosConfigurations` system builds and `homeConfigurations` activation
   packages from that flake, then groups them by derivation system. The runner
   mapping currently supports `x86_64-linux` and `aarch64-linux`; an unknown
   system fails discovery rather than being skipped. The workflow can be
   started manually in Actions; without a dispatch SHA it builds the source
   repository's `main` branch.
2. Generate your own signing key and keep the secret private:

   ```sh
   nix key generate-secret --key-name my-cache-1 > cache-secret.key
   nix key convert-secret-to-public < cache-secret.key
   ```

   Store the *entire contents* of `cache-secret.key` as the fork's Actions
   secret `CACHE_SIGNING_KEY`. Do not commit the secret key. Replace
   `CACHE_PUBLIC_KEY` in the workflow with the printed public key; use the same
   public key when starting your proxy and configuring Nix. In your fork,
   change the `services.nix-cache.publicKey` option's default or set the option
   explicitly. The example commands above contain **this repository's** key,
   not yours.
3. Replace the repository-specific URLs in your proxy command with your fork's
   Releases URLs. The workflow's `GITHUB_REPOSITORY`-based asset URLs already
   follow the fork. Trigger the `publish` workflow manually and confirm that
   its latest release contains `index.json` before using the fork as a cache.

If another repository should publish automatically, give its workflow a token
with permission to dispatch events to your fork and send a
`dotfiles-flake-updated` repository dispatch with `client_payload.sha` set to
the source commit to build. The sender must dispatch *after* pushing that
commit. See `.github/workflows/publish.yml` for the expected event; there is
no need to copy the example automation from this README.

## How it works

The workflow publishes closures incrementally to a rolling `cache-live` GitHub
Release while using the previous release's `index.json` via the local
`nix-cache` proxy during CI builds.

Each run evaluates configuration output paths once and skips `nix build` for
targets already present in the previous `index.json`, reconstructing their
private closures from indexed `References:`. Only changed targets are built,
filtered against `cache.nixos.org`, signed, and packed (with `zstd` compression
by default, while preserving backward compatibility with uncompressed `none`
entries) into immutable chunks (up to 1 GiB each). Chunks with less than 50%
live bytes or excess small delta chunks are compacted automatically. Per-arch
shard indexes are merged into `index.json`; if nothing changed, the publish step
is a no-op. Otherwise the previous index is rotated to `index.prev.json` before
updating `index.json`. The proxy exposes standard Nix binary-cache endpoints
(serving both `.nar` and `.nar.zst`), revalidates `index.json` with `ETag`
(`304 Not Modified`), and streams NARs via validated byte-range requests.

Garbage collection deletes any `chunk-*.bin` asset on `cache-live` (and any
legacy `cache-*` release or tag) no longer referenced by either `index.json` or
`index.prev.json`. A cached index may outlive the one-generation grace window,
so refresh the proxy if downloads start returning 404.

## Development

```sh
go test ./...
nix flake check
```
