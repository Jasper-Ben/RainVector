{
  description = "RainVector development shell";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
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
    };
}
