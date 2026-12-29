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
      # web/server.go embeds web/static.
      ./web/static
      # Golden pages checked by the build's tests.
      ./web/testdata
    ];
  };
  vendorHash = "sha256-T2ABoocKB8vMP4VhpKAEf9yjH/XnOdbeXo4cE+Yp2j0=";
  meta.mainProgram = "nefit-homekit";
}
