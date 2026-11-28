{
  description = "gh-gate: GitHub actions on the owner's account, approved per request";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAll = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAll (pkgs: rec {
        gh-gate = pkgs.callPackage ./nix/package.nix { };
        default = gh-gate;
        # Test helper used by the VM test; not meant for deployment.
        fake-github = gh-gate.fakeGithub;
      });

      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.git
            pkgs.gopls
          ];
          env.CGO_ENABLED = "0";
        };
      });

      nixosModules = {
        server = import ./nix/server.nix self;
        client = import ./nix/client.nix self;
      };

      checks = forAll (
        pkgs:
        {
          # The package build runs the Go tests.
          go-tests = self.packages.${pkgs.system}.gh-gate;
        }
        // nixpkgs.lib.optionalAttrs pkgs.stdenv.isLinux {
          vm = pkgs.testers.runNixOSTest (import ./nix/vm-test.nix self);
        }
      );

      formatter = forAll (pkgs: pkgs.nixfmt);
    };
}
