# callPackage-style, so `.override { buildGoModule = …; }` swaps the Go.
{ lib, buildGoModule }:
buildGoModule {
  pname = "nefit-homekit";
  version = "0-unstable-2026-11-28";
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      (lib.fileset.fileFilter (f: f.hasExt "go") ./.)
      # web/server.go embeds web/static/app.js.
      ./web/static
    ];
  };
  vendorHash = "sha256-rIj9fsDI4QHZTtdpcQall3uDFDMJjUmJHEXzUZwpIcM=";
  meta.mainProgram = "nefit-homekit";
}
