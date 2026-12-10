# Nix flake

This repo is importable as a Nix flake. The flake packages **this fork's own
source**, so every commit is packaged as-is — no src-hash maintenance, ever.
The only hashes that can go stale are the Go vendor hash and the pnpm store
hash. The Go vendor hash covers the `go mod vendor` output, so it changes
when `go.mod`/`go.sum` change **or** when a source file starts importing a
new package from an already-required module. The pnpm hash changes when
`web/pnpm-lock.yaml` changes. Update them manually if a build fails with a
hash mismatch (re-derive with `nix build .#packages.<system>.cliproxyapi-with-ui`
and copy the reported hash into `nix/package.nix`).

## Quick start (NixOS)

```nix
# flake.nix of your config
{
  inputs.cliproxyapi.url = "github:Waffleophagus/CLIProxyAPI";
  # optional: keep nixpkgs consistent
  # inputs.cliproxyapi.inputs.nixpkgs.follows = "nixpkgs";
}
```

```nix
# in your NixOS configuration
{ inputs, ... }: {
  imports = [ inputs.cliproxyapi.nixosModules.default ];

  services.waffleproxy = {
    enable = true;
    openFirewall = false;          # keep it local unless you need otherwise
    settings = {
      server.host = "127.0.0.1";
      server.port = 8317;
      # secrets from files, substituted at service start:
      # access.api-keys = [ { _secret = "/run/secrets/cliproxyapi-api-key"; } ];
    };
  };
}
```

The module renders `settings` to `/var/lib/waffleproxy/config.yaml` on every
start; any `._secret = "/path"` value is replaced with the contents of that
file (passed in via systemd `LoadCredential`), so keys never live in the Nix
store. OAuth logins persist in the `StateDirectory`
(`/var/lib/waffleproxy`).

## Outputs

- `packages.<system>.cliproxyapi` — server binary, placeholder web UI
- `packages.<system>.cliproxyapi-with-ui` — server with the Svelte management
  UI built and embedded (default)
- `packages.<system>.default` — alias for `cliproxyapi-with-ui`
- `overlays.default` — adds `waffleproxy` / `waffleproxy-with-ui` to pkgs
  (namespaced so it can coexist with nixpkgs' `cliproxyapi` package)
- `nixosModules.default` — `services.waffleproxy`

To run the UI-less build with the management UI served as the placeholder
page, set `services.waffleproxy.package = inputs.cliproxyapi.packages.${pkgs.system}.cliproxyapi;`.

## Notes

- The default nixpkgs input is pinned to `nixos-26.11`; PR it if you need
  something else.
- The module is named `services.waffleproxy` (not `services.cliproxyapi`) so
  it can coexist with nixpkgs' built-in `services.cliproxyapi` module (present
  in nixpkgs >= 26.11) without an "option already declared" collision. It is
  modeled on that upstream module, so configs port over 1:1.
- Version string = the git commit the package was built from.
