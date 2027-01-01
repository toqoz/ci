{
  description = "Queue the checks in ci.yaml and sign off the commit";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "aarch64-darwin"
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: {
        default = pkgs.buildGoModule {
          pname = "ci";
          version = self.shortRev or "dirty";
          src = self;
          # Update this after every change to go.mod or go.sum. See README.md.
          vendorHash = "sha256-XnqbC0ja7iNzQD42THPfaiZ2Tz64VxQLXUWvrG317Cs=";
          # The tests need git and depend on timing, so they do not run on install.
          doCheck = false;
          meta = {
            description = "Local CI runner that signs off commits";
            homepage = "https://github.com/toqoz/ci";
            license = pkgs.lib.licenses.bsd3;
            mainProgram = "ci";
            platforms = systems;
          };
        };
      });

      apps = forAllSystems (pkgs: {
        default = {
          type = "app";
          program = pkgs.lib.getExe self.packages.${pkgs.stdenv.hostPlatform.system}.default;
          meta.description = "Queue the checks in ci.yaml";
        };
      });

      # nix flake check builds the package.
      checks = forAllSystems (pkgs: {
        default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go ];
        };
      });
    };
}
