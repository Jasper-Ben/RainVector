{
  description = "RainVector development shell and local Go checks";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # The Go module as a clean source tree: the module files, the package
      # sources, the committed fixtures the tests read, and the script that
      # runs the checks. Nothing else reaches the build, so a green run cannot
      # depend on a file that a fresh clone would not have. New top-level Go
      # source directories have to be added here.
      moduleSource =
        pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.unions [
            ./go.mod
            ./go.sum
            ./cmd
            ./internal
            ./testdata
            ./tools/check.sh
          ];
        };

      # Build and test the module in a sandbox with no network and no ambient Go
      # caches. The check phase calls tools/check.sh, the same entry point a
      # hosted runner calls directly, so no environment reimplements the checks:
      # the script holds them, while this derivation's own phases add the
      # compiler and linker as further ways to fail. Either way a failing build,
      # vet step or test fails the derivation, and so the driver that builds it.
      # The binaries the install phase leaves in the result are incidental.
      goChecks =
        pkgs:
        pkgs.buildGoModule {
          pname = "rainvector";
          # No release has been cut yet; the flake input and go.sum pin what is
          # actually built.
          version = "0.0.0";
          src = moduleSource pkgs;
          # Module dependencies fetched from the public Go module proxy, named
          # by go.mod and go.sum. Replace with the hash nix reports after a
          # dependency change.
          vendorHash = "sha256-SI6dmlNq0jjIYS0x9orYDgLnz9boSckUsMevfe2BlHE=";
          # The calculation core and the HDF5 reader are pure Go, so no C
          # toolchain takes part in the result.
          env.CGO_ENABLED = 0;
          checkPhase = ''
            runHook preCheck
            bash tools/check.sh
            runHook postCheck
          '';
          meta = {
            description = "RainVector offline trip evaluation";
            homepage = "https://github.com/Jasper-Ben/RainVector";
            license = pkgs.lib.licenses.mit;
          };
        };
    in
    {
      # Go for the product code; Python with h5py and pyproj for the independent
      # reference reader used by the KNMI feasibility checks.
      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShellNoCC {
          packages = with pkgs; [
            go_1_27
            git
            (python3.withPackages (
              ps: [
                ps.h5py
                ps.numpy
                ps.pyproj
              ]
            ))
          ];
        };
      });

      # The local test driver: `nix flake check` builds and tests the Go module
      # for the current system and exits non-zero when a build or a test fails.
      checks = forAllSystems (pkgs: {
        go = goChecks pkgs;
      });
    };
}
