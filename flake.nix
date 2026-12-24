{
  description = "RainVector development shell and local Go checks";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # The Go module as a clean source tree: the module files, the package
      # sources, the committed fixtures the tests read, the script that
      # runs the checks, and the deployment a check of this repository must
      # be able to start. Nothing else reaches the build, so a green run
      # cannot depend on a file that a fresh clone would not have. New
      # top-level Go source directories have to be added here.
      moduleSource =
        pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.unions [
            ./go.mod
            ./go.sum
            ./cmd
            ./internal
            ./mobile
            ./testdata
            ./tools/check.sh
          ];
        };

      # One Go module, built one program at a time wherever a single
      # program is what a consumer needs: the checked derivation below
      # builds and tests everything, the container images each carry their
      # own command alone.
      goModule = pkgs: args: pkgs.buildGoModule ({
        pname = "rainvector";
        # No release has been cut yet; the flake input and go.sum pin what is
        # actually built.
        version = "0.0.0";
        src = moduleSource pkgs;
        # Module dependencies fetched from the public Go module proxy, named
        # by go.mod and go.sum. Replace with the hash nix reports after a
        # dependency change.
        vendorHash = "sha256-JRd5Z40bwj2QbxOXSPdAQ8gh0Fbm2qTSHqXVi2guaFY=";
        # The calculation core and the HDF5 reader are pure Go, so no C
        # toolchain takes part in the result.
        env.CGO_ENABLED = 0;
      } // args);

      # Build and test the module in a sandbox with no network and no ambient Go
      # caches. The check phase calls tools/check.sh, the same entry point a
      # hosted runner calls directly, so no environment reimplements the checks:
      # the script holds them, while this derivation's own phases add the
      # compiler and linker as further ways to fail. Either way a failing build,
      # vet step or test fails the derivation, and so the driver that builds it.
      # The binaries the install phase leaves in the result are incidental.
      goChecks = pkgs: goModule pkgs {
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

      binary =
        pkgs: name: goModule pkgs {
          pname = "rainvector-${name}";
          doCheck = false;
          subPackages = [ "cmd/${name}" ];
        };

      # What the compose smoke carries into its virtual machine: the
      # deployment directory, the fixtures the controlled provider serves,
      # and the smoke script itself. The Go sources ride in as binaries.
      smokeSource =
        pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.unions [
            ./deploy
            ./testdata
            ./tools/compose-smoke.sh
          ];
        };

      # The images of the compose deployment, rebuilt from this module and
      # from nixpkgs nginx. They stand in for the Dockerfile builds (which
      # would need a registry the sandbox does not have) without replacing
      # anything the deployment itself is made of: the same compose file,
      # the same proxy configuration, the same store volume, the same
      # binaries the module was tested with.
      composeImages =
        pkgs:
        let
          linkToBin =
            name: paths:
            pkgs.buildEnv {
              inherit name paths;
              pathsToLink = [ "/bin" ];
            };
        in
        {
          cache = pkgs.dockerTools.buildImage {
            name = "localhost/rainvector-cache-smoke";
            tag = "local";
            copyToRoot = linkToBin "cache-root" [ (binary pkgs "rainvector-cache") ];
            config = {
              Entrypoint = [ "/bin/rainvector-cache" ];
              User = "10001:10001";
              WorkingDir = "/var/lib/rainvector";
              Env = [ "HOME=/var/lib/rainvector" ];
            };
          };
          provider = pkgs.dockerTools.buildImage {
            name = "localhost/rainvector-testprovider-smoke";
            tag = "local";
            copyToRoot = linkToBin "provider-root" [ (binary pkgs "rvtestprovider") ];
            config = { Entrypoint = [ "/bin/rvtestprovider" ]; };
          };
          proxy = pkgs.dockerTools.buildImage {
            name = "docker.io/library/nginx";
            tag = "1.29-alpine";
            copyToRoot = [
              (linkToBin "proxy-root" [ pkgs.nginx ])
              # nginx.conf drops the workers to nobody; a root filesystem
              # built by Nix would leave that name unresolvable.
              (pkgs.runCommand "proxy-etc" { } ''
                mkdir -p $out/etc
                echo 'nobody:x:65534:65534:nobody:/:/sbin/nologin' >$out/etc/passwd
                echo 'nobody:x:65534:' >$out/etc/group
              '')
              # nginx opens the error log it was compiled with before it
              # reads any config; the config sends everything elsewhere,
              # but the compiled default still has to exist to open.
              (pkgs.runCommand "proxy-log-dir" { } ''
                mkdir -p $out/var/log/nginx
              '')
              pkgs.busybox
            # The proxy's start command is a shell one-liner in compose.yaml;
            # nginx from Nix would not carry one, so busybox's does — and its
            # store path rides along, or the applet links below dangle.
            (pkgs.runCommand "proxy-shell" { } ''
              mkdir -p $out/bin
              ln -s ${pkgs.busybox}/bin/busybox $out/bin/busybox
              for a in sh sed awk mkdir chown; do
                ln -s busybox $out/bin/$a;
              done
            '')
            ];
            config = {
              Entrypoint = [ "/bin/nginx" ];
              Env = [ "PATH=/bin" ];
            };
          };
        };

      # The compose smoke check: tools/compose-smoke.sh driving the
      # deployment of deploy/compose inside a virtual machine with a real
      # container runtime, real publication and retrieval and real
      # restarts — and no network at all, which is why the controlled
      # provider stands in for KNMI.
      composeSmoke =
        pkgs:
        pkgs.testers.runNixOSTest {
          name = "rainvector-compose-smoke";
          globalTimeout = 3600;
          nodes.machine =
            { ... }:
            {
              # The same runtime the smoke is written against — podman
              # (rootful, as in any unprivileged-namespace-free machine)
              # with its compose translation layer.
              virtualisation.podman.enable = true;
              environment.systemPackages = with pkgs; [
                podman
                podman-compose
                curl
                openssl
              ];
              # The deployment rides in as a filesystem, read-only: the
              # smoke needs the compose files, the fixtures and its own
              # script, and nothing it runs writes into this tree.
              environment.etc."rainvector-smoke".source = smokeSource pkgs;
            };
          testScript =
            { ... }:
            let
              images = composeImages pkgs;
            in
            ''
              machine.start()
              machine.wait_for_unit("podman.socket")
              machine.wait_until_succeeds("podman info", timeout=180)
              machine.succeed("podman load < ${images.cache}")
              machine.succeed("podman load < ${images.proxy}")
              machine.succeed("podman load < ${images.provider}")
              # A layer built by Nix owns its paths as root; name the volume
              # first and hand its store directory to uid 10001, the job the
              # image's filesystem would otherwise do on first use.
              # The smoke script overrides the project name, so the volume
              # this chown must reach carries the smoke project's prefix.
              machine.succeed("podman volume create rainvector-cache-smoke_store")
              machine.succeed(
                "podman run --rm --entrypoint sh -v rainvector-cache-smoke_store:/v "
                + "docker.io/library/nginx:1.29-alpine -c 'mkdir -p /v && chown 10001:10001 /v'"
              )
              status, out = machine.execute(
                "RAINVECTOR_BIN=${(binary pkgs "rainvector")}/bin/rainvector "
                + "RUNTIME_CMD=podman COMPOSE_CMD=podman-compose "
                + "SMOKE_UP_ARGS=--no-build "
                + "bash /etc/rainvector-smoke/tools/compose-smoke.sh"
              )
              print(out)
              assert status == 0, "compose smoke failed with exit code %d" % status
            '';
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

      # The local test driver: `nix flake check` builds and tests the Go
      # module for the current system, and runs the compose smoke check on
      # x86_64 Linux, where the deployment can boot a real container
      # runtime. It exits non-zero when a build, a test or the deployment
      # itself fails.
      checks = forAllSystems (
        pkgs:
        {
          go = goChecks pkgs;
        }
        // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.isLinux && pkgs.stdenv.hostPlatform.isx86_64) {
          compose-smoke = composeSmoke pkgs;
        }
      );
    };
}
