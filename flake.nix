{
  description = "Nefit Easy HomeKit Bridge";

  # Inputs are tack pins (.tack/pins.toml); `tack update` moves them. These
  # placeholders only let plain flakes `follows` them (manic-systems/tack#260).
  inputs = {
    empty = {
      url = "file+https://raw.githubusercontent.com/NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356/nixos/tests/empty-file";
      flake = false;
    };
    nixpkgs.follows = "empty";
    go.follows = "empty";
    flake-utils.follows = "empty";
  };

  outputs =
    { self, ... }@args:
    let
      inputs = (import ./.tack) {
        overrides = args.tackOverrides or { };
        flakeInputs = args;
      };
      inherit (inputs) nixpkgs flake-utils;
      kn = inputs.kranix.lib;

      callApp = pkgs: kn.callGoApp pkgs inputs.go ./package.nix { };

      common = {
        root = ./.;
        pname = "nefit-homekit";
        vendorHash = "sha256-rIj9fsDI4QHZTtdpcQall3uDFDMJjUmJHEXzUZwpIcM=";
        goSource = inputs.go;
        # web/server.go embeds web/static/app.js.
        embedDirs = [ (./. + "/web/static") ];
      };
    in
    # eachDefaultSystem still lists x86_64-darwin, which nixpkgs 26.11 dropped:
    # evaluating any output for it throws.
    flake-utils.lib.eachSystem [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (
      system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
        c = common // {
          inherit pkgs;
          package = callApp pkgs;
        };
        devTools = kn.goDevTools c;
        inherit (devTools) go;
      in
      {
        devShells.default = pkgs.mkShell {
          buildInputs =
            builtins.attrValues devTools
            ++ (with pkgs; [
              entr # file watcher for auto-testing
              git
              prek # pre-commit hooks
              nixfmt # Nix formatter (RFC 166)
              prettier
            ]);
        };

        # Custom apps for common tasks
        apps = {
          test = {
            type = "app";
            meta.description = "Run tests with coverage summary";
            program = toString (
              pkgs.writeShellScript "test" ''
                set -e
                ${go}/bin/go test -v -cover -coverprofile=coverage.out ./...
                ${go}/bin/go tool cover -func=coverage.out | tail -n 1
              ''
            );
          };

          lint = {
            type = "app";
            meta.description = "Run golangci-lint";
            program = toString (
              pkgs.writeShellScript "lint" ''
                set -e
                echo "🔍 Running golangci-lint..."
                ${devTools.golangci-lint}/bin/golangci-lint run ./...
              ''
            );
          };

          test-race = {
            type = "app";
            meta.description = "Run tests with the race detector";
            program = toString (
              pkgs.writeShellScript "test-race" ''
                set -e
                echo "🏃 Running tests with race detector..."
                ${go}/bin/go test -race ./...
                echo "✅ No race conditions detected!"
              ''
            );
          };

          coverage = {
            type = "app";
            meta.description = "Generate HTML coverage report";
            program = toString (
              pkgs.writeShellScript "coverage" ''
                set -e
                echo "📊 Generating coverage report..."
                ${go}/bin/go test -coverprofile=coverage.out ./...
                ${go}/bin/go tool cover -html=coverage.out -o coverage.html
                echo "✅ Coverage report generated: coverage.html"

                # Try to open in browser if available
                if command -v xdg-open > /dev/null; then
                  xdg-open coverage.html
                elif command -v open > /dev/null; then
                  open coverage.html
                fi
              ''
            );
          };
        };

        packages.default = callApp pkgs;

        formatter = kn.formatter c;

        # Gate checks via the shared kranix library, merged with the
        # NixOS VM tests (gated to manual dispatch in CI).
        checks = {
          build = callApp pkgs;
          golangci-lint = kn.goLint c;
          formatting = kn.goFormat c;
        }
        // {
          module-test = import ./nix/test.nix {
            inherit pkgs self;
          };

          integration-test = import ./nix/integration-test.nix {
            inherit pkgs self;
          };
        };
      }
    )
    // {
      # NixOS module
      nixosModules.default = import ./nix/module.nix { inherit callApp; };

      # Builds with the consumer's nixpkgs and our Go; exports only the package.
      overlays.default = final: _: { nefit-homekit = callApp final; };
    };
}
