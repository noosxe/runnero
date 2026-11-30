{ pkgs }:

let
  # Temporary: haskellPackages.spdx and language-docker have dependency bounds
  # (Cabal-syntax, time) that exclude the versions hadolint is built with, so
  # hadolint fails to build on current nixpkgs-unstable. Remove this override
  # once hadolint builds upstream (NixOS/nixpkgs#594855).
  hadolint = pkgs.haskell.lib.compose.justStaticExecutables (
    pkgs.haskellPackages.override {
      overrides = _self: super: {
        spdx = pkgs.haskell.lib.compose.doJailbreak super.spdx;
        language-docker = pkgs.haskell.lib.compose.doJailbreak super.language-docker;
      };
    }
  ).hadolint;
in
pkgs.mkShell {
  name = "runnero-dev-shell";

  packages = with pkgs; [
    # Go and Go Tools
    # Pinned: tsnet (RUN-155) requires go >= 1.26.6; matches the
    # golang:1.27-alpine build stage in Dockerfile.supervisor
    go_1_27
    gopls
    gotools
    golangci-lint

    # Database / Code Generation
    sqlc
    goose
    protobuf
    protoc-gen-go
    protoc-gen-go-grpc
    buf
    air

    # Containerization & Orchestrators
    docker
    docker-compose

    # VCS & Command-line Tools
    git
    curl
    gh
    gnumake
    # flock for the E2E make targets (Makefile test-e2e/test-e2e-ui/
    # clean-e2e advisory lock): util-linux ships only on Linux hosts,
    # so macOS devshells need it provided here to run the suite.
    util-linuxMinimal

    # Frontend & Web UI (M8)
    nodejs
    pnpm

    # Linting & Formatting
    golangci-lint
    oxlint
    shellcheck
    shfmt
  ] ++ [ hadolint ];

  shellHook = ''
    echo "======================================================="
    echo "   🛡️ runnero Nix Development Shell Loaded 🛡️"
    echo "   Go:              $(go version | awk '{print $3}')"
    echo "   Node:            $(node --version)"
    echo "   pnpm:            v$(pnpm --version)"
    echo "   Make:            v$(make --version | head -n1 | awk '{print $3}')"
    echo "   golangci-lint:   $(golangci-lint --version | awk '{print $4}')"
    echo "   hadolint:        $(hadolint --version | head -n1 | awk '{print $4}')"
    echo "   oxlint:          $(oxlint --version | awk '{print $2}')"
    echo "   shellcheck:      $(shellcheck --version | grep 'version:' | awk '{print $2}')"
    echo "   shfmt:           $(shfmt --version)"
    echo "======================================================="
  '';
}
