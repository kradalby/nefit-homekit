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
      # Golden pages checked by the build's tests.
      ./web/testdata
    ];
  };
  vendorHash = "sha256-1kox7KknZwTIqDp5bBIjrkOn5kSjM1XzXwHN+A58M14=";
  meta.mainProgram = "nefit-homekit";
}
