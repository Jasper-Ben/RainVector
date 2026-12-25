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
            ./tools/helm-check.sh
            ./deploy/helm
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
        vendorHash = "sha256-aKIh4tT7UyrXERpJKp31qDhi4XSIiHuvC1QxJsbf7DM=";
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
              (linkToBin "proxy-root" [ pkgs.nginx pkgs.curl ])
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

      # The chart and the script that renders its supported deployment shapes
      # and checks that invalid configurations are refused.
      chartSource =
        pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.unions [
            ./deploy/helm
            ./tools/helm-check.sh
          ];
        };

      # The chart's own check: tools/helm-check.sh linting the chart, rendering
      # the shapes a deployment can take, and holding each rendered manifest
      # against strict Kubernetes 1.37 API schemas. Fixed-output downloads
      # supply the schemas before the check runs without network access.
      chartCheck =
        pkgs:
        let
          schemaBase = "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/d1c4696e4196b30341bd6831f1eaead0585ce936/v1.37.0-standalone-strict";
          schemas = pkgs.linkFarm "rainvector-kubernetes-schemas" (pkgs.lib.mapAttrsToList
            (name: hash: {
              name = "${name}.json";
              path = pkgs.fetchurl {
                inherit hash;
                url = "${schemaBase}/${name}.json";
              };
            })
            {
              deployment-apps-v1 = "sha256-C2RFHAuMNuoG3+v5UnGIEK4koHd5+w7SprA/HMhzWlQ=";
              ingress-networking-v1 = "sha256-Tg9jrYTCvyJWXkidH0uIXdqp9r98/x3dViVTdgr+TXk=";
              networkpolicy-networking-v1 = "sha256-9jJMxGT2IiiwQY9DjRZyCOT4bH42d7ow9gjnmosmunk=";
              persistentvolumeclaim-v1 = "sha256-ce93ujDZbsbQe8/Yr5iEq4P02HdIRXnK1/UXgEIWvBw=";
              poddisruptionbudget-policy-v1 = "sha256-D34g8mg6LFobiQoU+IN9QccN0CN+tEuh9CBK6cITj00=";
              service-v1 = "sha256-i/AZhU2u1RHnwXSJaomBc/pl2I7Fk3xoejcwPUzJNRs=";
              serviceaccount-v1 = "sha256-gZPWw1YUdcbT1cROH67bHfU5BTc9kEvBcBVpQybWWc8=";
            });
        in
        pkgs.runCommand "rainvector-chart-check"
          { nativeBuildInputs = [ pkgs.kubernetes-helm pkgs.kubeconform ]; }
          ''
            HOME=$TMPDIR \
              HELM_CHECK_SCHEMA_LOCATION='${schemas}/{{.ResourceKind}}{{.KindSuffix}}.json' \
              bash ${chartSource pkgs}/tools/helm-check.sh
            touch $out
          '';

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
              # The bucket this machine's second run publishes into, on the
              # shelf the smoke is written against — RustFS, the same package the
              # host smoke ends up talking to — answering on every interface, on
              # path-style addressing, which is what the deployment is told to
              # use. Every interface because the deployment asks for the bucket
              # from inside a container's network namespace, where the machine's
              # loopback is the container's own address and nothing answers.
              # No ordering edge between the shelf and podman: an ordering cycle
              # is broken by systemd dropping one of the jobs, and the job it
              # would drop is this one. The smoke asks for the listener by name
              # when it needs it, which is the only dependency worth stating.
              # The deployment asks for the bucket from inside a container's
              # network namespace, so the request arrives over a bridge rather
              # than over loopback, and this machine's firewall answers questions
              # about ports by number: the shelf's port has to be named here or
              # the answer is a refusal no amount of retrying will change.
              networking.firewall.allowedTCPPorts = [ 9000 ];
              systemd.services.rainvector-shelf = {
                wantedBy = [ "multi-user.target" ];
                serviceConfig = {
                  DynamicUser = true;
                  StateDirectory = "rainvector-shelf";
                  # Every interface, not loopback: the deployment reaches the
                  # shelf from inside a container's network namespace, where
                  # 127.0.0.1 is the container and nothing answers. The machine's
                  # own probe uses loopback all the same, and the containers are
                  # told to ask the host by the name podman answers for it.
                  ExecStart =
                    "${pkgs.rustfs}/bin/rustfs server /var/lib/rainvector-shelf"
                    + " --address :9000"
                    + " --access-key rainvector --secret-key rainvector-shelf-key";
                };
              };
              # The deployment rides in as a filesystem, read-only: the
              # smoke needs the compose files, the fixtures and its own
              # script, and nothing it runs writes into this tree.
              environment.etc."rainvector-smoke".source = smokeSource pkgs;
            };
          testScript =
            { ... }:
            let
              images = composeImages pkgs;
              provisionShelf = pkgs.writeShellScript "rainvector-smoke-provision-shelf" ''
                set -euo pipefail
                shelf=http://127.0.0.1:9000
                iam=$shelf/rustfs/admin/v3
                bucket=rainvector-smoke
                writer=rainvector-writer
                writer_key=rainvector-writer-key
                reader=rainvector-reader
                reader_key=rainvector-reader-key
                admin() {
                  curl --fail-with-body --silent --show-error --max-time 10 \
                    --aws-sigv4 aws:amz:us-east-1:s3 --user rainvector:rainvector-shelf-key "$@"
                }
                grant() {
                  local id=$1 key=$2 policy=$3 bucket_actions=$4 object_actions=$5
                  printf '{"secretKey":"%s","status":"enabled"}' "$key" |
                    admin -X PUT --data-binary @- "$iam/add-user?accessKey=$id"
                  admin -X PUT --data-binary "{
                    \"Version\":\"2012-10-17\",
                    \"Statement\":[
                      {\"Effect\":\"Allow\",\"Action\":[$bucket_actions],\"Resource\":[\"arn:aws:s3:::$bucket\"]},
                      {\"Effect\":\"Allow\",\"Action\":[$object_actions],\"Resource\":[\"arn:aws:s3:::$bucket/*\"]}
                    ]
                  }" "$iam/add-canned-policy?name=$policy"
                  admin -X PUT --data-binary "" \
                    "$iam/set-user-or-group-policy?policyName=$policy&userOrGroup=$id&isGroup=false"
                }
                admin -X PUT --data-binary "" "$shelf/$bucket"
                grant "$writer" "$writer_key" smoke-bucket-write '"s3:ListBucket"' \
                  '"s3:GetObject","s3:PutObject","s3:DeleteObject","s3:AbortMultipartUpload"'
                grant "$reader" "$reader_key" smoke-bucket-read '"s3:GetBucketLocation","s3:ListBucket"' \
                  '"s3:GetObject"'

                credentials() {
                  install -m 644 /dev/null "$1"
                  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$2" "$3" >"$1"
                }
                credentials /tmp/shelf-credentials "$writer" "$writer_key"
                credentials /tmp/shelf-credentials-read "$reader" "$reader_key"
              '';
              # One deployment and one script, two shelves: what differs between
              # the runs is the store file and the few variables that store reads,
              # so the pair is a list of assignments over a shared command rather
              # than two commands kept alike by hand.
              runSmoke =
                env:
                pkgs.lib.concatStringsSep " " (
                  [ "RAINVECTOR_BIN=${(binary pkgs "rainvector")}/bin/rainvector" ]
                  ++ env
                  ++ [
                    "RUNTIME_CMD=podman"
                    "COMPOSE_CMD=podman-compose"
                    "SMOKE_UP_ARGS=--no-build"
                    "bash"
                    "/etc/rainvector-smoke/tools/compose-smoke.sh"
                  ]
                );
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
              status, out = machine.execute("${runSmoke [ ]}")
              print(out)
              assert status == 0, "compose smoke on the directory store failed with exit code %d" % status

              # The same deployment on the same machine with a bucket for a
              # shelf, and no volume anywhere: ADR 0003's second axis, checked
              # by the same script rather than by a different one. The bucket is
              # made here and not by the cache, because a cache that creates its
              # own storage also gets to choose its versioning and its lifecycle
              # rules, and DESIGN.md 8.2 says it does not.
              # Reachable from where it is used, not only from the machine's own
              # loopback: the deployment asks for the bucket from inside a
              # container's network namespace, over the podman bridge.
              # Readiness, not reachability: the deployment asks the shelf for
              # the bucket from inside its own network, and the run that follows
              # is what says whether the address it used was the right one. A
              # probe from here would answer about a bridge the deployment does
              # not use, because the compose project makes its own network with
              # its own gateway.
              machine.wait_until_succeeds(
                "curl -fsS -o /dev/null --max-time 2 http://127.0.0.1:9000/health/ready",
                timeout=180,
              )
              machine.succeed("${provisionShelf}")
              status, out = machine.execute(
                "${runSmoke [
                  ''SMOKE_STORE_FILE=/etc/rainvector-smoke/deploy/compose/store-s3.yaml''
                  ''RAINVECTOR_STORE_ROOT=''
                  ''RAINVECTOR_S3_BUCKET=rainvector-smoke''
                  ''RAINVECTOR_S3_ENDPOINT=http://host.containers.internal:9000''
                  ''RAINVECTOR_S3_ALLOW_INSECURE_HTTP=true''
                  ''RAINVECTOR_S3_CREDENTIALS_FILE=/tmp/shelf-credentials''
                  ''RAINVECTOR_S3_CACHE_CREDENTIALS_FILE=/tmp/shelf-credentials-read''
                ]}"
              )
              print(out)
              assert status == 0, "compose smoke on the bucket store failed with exit code %d" % status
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
            # The deployment tools, because both placement shapes are
            # first-class (ADR 0003): the chart check and the smokes drive
            # them, and a Kubernetes deployment has to be debuggable from the
            # same shell that edits it.
            kubernetes-helm
            kubeconform
            kubectl
            kind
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
        // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.isLinux) {
          chart = chartCheck pkgs;
        }
        // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.isLinux && pkgs.stdenv.hostPlatform.isx86_64) {
          compose-smoke = composeSmoke pkgs;
        }
      );
    };
}
