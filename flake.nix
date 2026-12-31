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
      # runs the checks, the deployment a check of this repository must
      # be able to start, and the advisory workflow whose policy a Go test
      # pins. Nothing else reaches the build, so a green run cannot depend
      # on a file that a fresh clone would not have. New top-level Go source
      # directories have to be added here.
      moduleSource =
        pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.unions [
            ./.github/workflows/checks.yml
            ./go.mod
            ./go.sum
            ./cmd
            ./internal
            ./mobile
            ./testdata
            ./tools/check.sh
            ./tools/helm-check.sh
            ./deploy/helm
            ./deploy/compose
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
        vendorHash = "sha256-9KM0ALdhNPNVbxhJ4h6w93ifhC3BjhIJFvXB+ZuKMiY=";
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

      # The proxy of the Compose deployment, named once: the reference the
      # image below is built under is the reference `podman load` installs
      # in the test virtual machine, and every run that asks for it inside
      # that machine reads these two lines.
      proxyImageName = "docker.io/library/nginx";
      proxyImageTag = "1.29-alpine";
      proxyImageRef = "${proxyImageName}:${proxyImageTag}";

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
            name = proxyImageName;
            tag = proxyImageTag;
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

      # The tool tools/release.sh asks for the next version number: a
      # Go build of the GitVersion-compatible calculator that reads
      # GitVersion.yml and the `+semver:` directives the commit messages
      # already carry. Pinned to a tag, built from source, and offered
      # under the name its configuration format belongs to; the shell
      # that cuts a release carries it because the release's version is
      # computed, never typed (issue #20).
      gitversion =
        pkgs:
        pkgs.buildGoModule {
          pname = "gitversion";
          version = "1.11.0";
          src = pkgs.fetchFromGitHub {
            owner = "MyCarrier-DevOps";
            repo = "go-gitsemver";
            rev = "v1.11.0";
            hash = "sha256-ZepI/ondSz4cIELEnPxan12DZhqTsF1mGOkFlNK/QjU=";
          };
          vendorHash = "sha256-3fU/pr52GF69cm+SmCcIqetfeJOGGqTJCm57qQKVkDw=";
          subPackages = [ "." ];
          postInstall = ''
            ln -s go-gitsemver $out/bin/gitversion
          '';
        };

      # The command set every script under tools/ is written against, named
      # rather than inherited. `mkShellNoCC` does bring a command set of its own
      # — the coreutils, gawk, gnused, gnugrep, diffutils, findutils, tar, gzip,
      # bash and `file` of the stdenv it is built against answer from the store
      # even when nothing is asked of the shell — but that is not the whole set
      # the scripts reach for. `ps` and `watch` come from procps, `which` from
      # which, and `unshare` from util-linux, which is how the Go tests run the
      # offline half of a check that otherwise skips, and none of those four is
      # in a bare shell: `nix develop` keeps the host's `PATH` behind its own, so
      # each would be whatever the machine happens to carry, which is the
      # disagreement the rest of this flake exists to prevent. The rest are
      # repeated here so the list says what a workflow gets instead of leaving
      # part of it to be inferred from whatever stdenv's version happens to
      # bundle, and the archivers are here because an operator inspecting a
      # deployment reaches for them in the same shell.
      shellTools = pkgs:
        with pkgs;
        [
          bashInteractive
          coreutils
          diffutils
          # `unshare --map-root-user --net`, which is how the Go tests check that
          # a client that cannot reach a network behaves as they say it does;
          # without it those tests skip, and a skip is not a pass.
          util-linux
          file
          findutils
          gawk
          gnugrep
          gnutar
          gnused
          gzip
          procps
          which
        ];

      # The Android toolchain the app build is pinned to (DESIGN.md 11.1,
      # tools/android-build.sh): the SDK platform and build-tools the Gradle
      # configuration names, the NDK revision the script reads out of
      # source.properties, platform-tools for the ADB harness, and a Gradle and
      # JDK that the script's own version gates accept.
      #
      # These are host tools, so they come from the pinned nixpkgs: `gradle` and
      # `go_1_27` are the versions themselves, and the Android team's packaging
      # of Google's downloads makes the layout the build expects — platforms,
      # build-tools and NDK side by side under one SDK root, with the license
      # files written rather than an interactive `sdkmanager` asked to accept
      # them. Google's licence permits using these components to build and
      # forbids redistributing them, which is why they are fetched from
      # dl.google.com by URL under a nixpkgs instance that permits unfree
      # packages, and why entering this shell counts as accepting Google's terms
      # on the operator's own behalf.
      #
      # Google ships the pinned build-tools and platform-tools as x86-64
      # executables, and NDK r27 carries a `linux-x86_64` host toolchain and no
      # other, so the packaging step needs a host that runs x86-64 binaries. The
      # shell is therefore offered on x86_64-linux, where every binary in it runs
      # natively; the alternative on an aarch64 machine is an x86_64 host rather
      # than a different pin, as the note beside this list says.
      androidPackages = system:
        import nixpkgs {
          inherit system;
          config = {
            # A licence predicate scoped to the Android components would be the
            # narrower way to say this, and it does not work: what the licence
            # gate reads is the configuration of the package set that composes
            # the components, which is why a second instance is imported at all
            # rather than the pinned one overridden — and the components are
            # named after the archives they download, so naming them here would
            # break the shell on an upstream rename rather than widen it. This
            # is therefore a statement about what the instance may fetch, not
            # about what it does: the Go toolchain, Gradle, the JDK and Git that
            # join the SDK in the shell are free packages, and they arrive in
            # the same store paths every other output uses.
            allowUnfree = true;
            android_sdk.accept_license = true;
          };
        };

      # The NDK revision tools/android-build.sh's header names, stated once:
      # the SDK composition that installs it, the variable that points a build
      # at it, and the source-build check below all read this one number.
      androidNdkRevision = "27.2.12479018";

      # The components the build pins, one argument set with the NDK left to the
      # caller: compileSdk and buildToolsVersion come from
      # android/app/build.gradle.kts, ndkVersion from the pin above. Neither the
      # emulator nor system images takes part in a build from this checkout, and
      # they are the gigabytes of the SDK.
      androidComponents = withNdk: {
        platformVersions = [ "35" ];
        buildToolsVersions = [ "37.0.0" ];
        ndkVersion = androidNdkRevision;
        includeNDK = withNdk;
        includeEmulator = false;
        includeSystemImages = false;
        includeCmake = false;
        includeExtras = [ ];
      };

      androidSdk = pkgs: withNdk: (pkgs.androidenv.composeAndroidPackages (androidComponents withNdk)).androidsdk;

      # The SDK and the JDK, named the way tools/android-build.sh reads them:
      # the SDK root, the NDK inside it, and a JDK on JAVA_HOME. The shell and
      # the source-build check both hand these to the same script, so the
      # spelling of the contract lives in one place.
      androidEnv = pkgs: sdk: {
        JAVA_HOME = pkgs.jdk21.home;
        ANDROID_HOME = "${sdk}/libexec/android-sdk";
        ANDROID_SDK_ROOT = "${sdk}/libexec/android-sdk";
        ANDROID_NDK_HOME = "${sdk}/libexec/android-sdk/ndk/${androidNdkRevision}";
      };

      # That SDK, pointed at the way tools/android-build.sh reads it: the SDK
      # root, the NDK inside it, and a JDK on JAVA_HOME. `adb` joins PATH from
      # inside the SDK, which is where tools/knmi-android-verify.sh looks for it.
      androidShell = system:
        let
          pkgs = androidPackages system;
          sdk = androidSdk pkgs true;
        in
        pkgs.mkShellNoCC ((androidEnv pkgs sdk) // {
          packages = with pkgs; [
            # The pin tools/android-build.sh compares `go env GOVERSION` to.
            go_1_27
            git
            # The compiler gomobile's host-side setup builds its cgo stubs
            # with; the Android halves are compiled by the NDK's own clang,
            # which gomobile names itself. Named here rather than left to
            # whatever the host's PATH carries, and named in
            # android/DEPENDENCIES.md beside the other build tools.
            stdenv.cc
            # The pin its Gradle gate compares `gradle --version` to, and a JDK
            # for the Kotlin compiler and AGP, which want 17 or 21.
            gradle
            jdk21
            sdk
          ] ++ shellTools pkgs;
          shellHook = ''export PATH="$ANDROID_HOME/platform-tools:$PATH"'';
          # Two things reachable from this shell and deliberately not in
          # `checks`, because both fetch Google's unfree downloads and
          # `nix flake check` builds every check it has: the pins the toolchain
          # is held to, and the app build itself over this checkout. Both are
          # named and described beside `androidSourceBuild` below.
          passthru.toolchainCheck = androidToolchainCheck system;
          passthru.sourceBuildCheck = androidSourceBuild system;
        });

      # What tools/android-build.sh would refuse a build over, checked rather
      # than asserted: the Go and Gradle versions it gates on, a build-tools and
      # a platform-tools binary actually executed on this host, and the SDK
      # platform its compileSdk names present on disk. The NDK revision is the
      # one thing deliberately not checked here: reading it means unpacking a
      # gigabyte-scale archive for ten bytes of `source.properties`, and the
      # build itself reads that file and refuses every revision but the one its
      # header names.
      androidToolchainCheck = system:
        let
          pkgs = androidPackages system;
          sdk = androidSdk pkgs false;
        in
        pkgs.runCommand "rainvector-android-toolchain" {
          nativeBuildInputs = with pkgs; [ go_1_27 gradle jdk21 ];
        } ''
          set -euo pipefail
          export HOME=$TMPDIR GRADLE_USER_HOME=$TMPDIR/gradle
          sdk=${sdk}/libexec/android-sdk
          [[ $(go env GOVERSION) == go1.27.4 ]]
          # aapt2 reports its version on stderr, so both streams are read.
          [[ $($sdk/build-tools/37.0.0/aapt2 version 2>&1) == "Android Asset Packaging Tool"* ]]
          [[ $($sdk/platform-tools/adb version 2>&1) == "Android Debug Bridge version"* ]]
          [[ -f $sdk/platforms/android-35/android.jar ]]
          [[ $(gradle --version | sed -nE 's/^Gradle ([0-9.]+).*/\1/p') == 8.14.9 ]]
          touch $out
        '';

      # What an Android build from source may read: the Go module the bindings
      # are generated from, the Gradle project that consumes them, and the
      # script that drives both. Evaluated from this git tree, the source Nix
      # hands a build is its tracked files, and `android/app/libs/` — where a
      # generated AAR sits — is not among them; a source copied in as a `path:`
      # would bring what git ignores along with the rest. So it is the refusal
      # below, not the source selection, that rules an archive out — which is the
      # only honest form of the claim: filesets select paths, paths select
      # directories, and a directory is as clean as the rule that emptied it.
      androidSource = pkgs:
        pkgs.lib.fileset.toSource {
          root = ./.;
          fileset = pkgs.lib.fileset.intersection
            (pkgs.lib.fileset.fromSource (pkgs.lib.cleanSource ./.))
            (pkgs.lib.fileset.unions [
              ./go.mod
              ./go.sum
              ./mobile
              ./internal
              ./android
              ./tools/android-build.sh
              ./tools/android-version.sh
            ]);
        };

      # The app built from this checkout, as a check: `tools/android-build.sh`
      # generating the bindings from ./mobile with the pinned Go toolchain, then
      # Gradle building the APK against the AAR it wrote — the same recipe the
      # shell runs, so the check and the developer command cannot drift apart
      # (issue #54). The script's own gates are the check's: go 1.27.4, Gradle
      # 8.14.9, NDK androidNdkRevision, platforms/android-35. What it then
      # proves by itself is that the tree it built held no AAR to reuse, that an
      # APK exists, and that its `libgojni.so` set is exactly the one the
      # generated AAR carried — every ABI the bindings were linked for rides in
      # the artifact, not only the Kotlin around them.
      #
      # Two things make this an explicit invocation rather than an entry in
      # `checks`: it fetches Google's unfree SDK and NDK, and while it builds
      # the Go module proxy and the Maven repositories
      # `android/settings.gradle.kts` names have to answer, so the derivation
      # declares `__noChroot` and Nix runs it outside the sandbox the other
      # checks live in — which a host with the default `sandbox = true` refuses
      # before any task starts. ADR 0015 is why that trade belongs to whoever
      # asks rather than to every `nix flake check`; the README, "Three shells,
      # three toolchains", the command, the host and the sandbox setting that
      # make it run.
      androidSourceBuild = system:
        let
          pkgs = androidPackages system;
          sdk = androidSdk pkgs true;
        in
        pkgs.runCommand "rainvector-android-source-build"
          ((androidEnv pkgs sdk) // {
            src = androidSource pkgs;
            nativeBuildInputs = with pkgs; [
              go_1_27
              git
              # What gomobile's host-side setup compiles its cgo stubs with;
              # the Android code itself is compiled by the NDK's clang.
              stdenv.cc
              gradle
              jdk21
              # What the check reads the finished APK and the AAR with.
              unzip
            ];
            # The Go module proxy and the Maven repositories answer while this
            # builds; see the note above.
            __noChroot = true;
            # And no binary cache is asked about: the verdict of this one *is*
            # the build, which a cache could only ever claim.
            allowSubstitutes = false;
          })
          ''
            set -euo pipefail
            # Gradle's home is named, not inherited: outside the sandbox the
            # build user's own directory is /var/empty, and a Gradle that
            # cannot write out its native library fails before it reads a word
            # of the build.
            export HOME=$TMPDIR/home GRADLE_USER_HOME=$TMPDIR/gradle
            mkdir -p "$HOME"
            # The recipe writes inside its own tree — the generated AAR beside
            # the module that reads it, the APK under build/ — so the read-only
            # source comes over as a writable copy before anything runs.
            cp --recursive --dereference --no-preserve=mode "$src" checkout
            cd checkout
            # An archive can reach this tree through a tracked path the fileset
            # names, or through a source that carried untracked files in the
            # first place. Either way the build must not read an AAR it did not
            # generate: Gradle takes every archive in app/libs.
            archives=$(find android -name '*.aar')
            if [[ -n $archives ]]; then
              printf 'the source tree carries an AAR (%s); this check builds the bindings\n' \
                  "$(tr '\n' ' ' <<<"$archives")" >&2
              exit 1
            fi
            RAINVECTOR_SOURCE_TREE=$src bash tools/android-build.sh debug
            apk=android/app/build/outputs/apk/debug/app-debug.apk
            [[ -f $apk ]] || { echo 'the build left no APK behind' >&2; exit 1; }
            install -Dm0644 "$apk" "$out/app-debug.apk"
            # The bindings ride in the artifact and not only in the tree, and
            # for every ABI they were linked for: the set of ABIs carrying a
            # libgojni.so is the same on both sides of the Gradle step.
            abis() {
              { unzip -Z1 "$1" "$2" || true; } |
                sed -E 's|^[^/]+/([^/]+)/[^/]*$|\1|' | sort
            }
            built=$(abis android/app/libs/rainvector.aar 'jni/*/libgojni.so')
            shipped=$(abis "$apk" 'lib/*/libgojni.so')
            [[ -n $built ]] || {
              echo 'the generated AAR carries no libgojni.so' >&2
              exit 1
            }
            if [[ $built != $shipped ]]; then
              printf 'the APK ships ABIs [%s] where the bindings built [%s]\n' \
                  "$(tr '\n' ' ' <<<"$shipped")" "$(tr '\n' ' ' <<<"$built")" >&2
              exit 1
            fi
            printf '%s\n' "$shipped" >$out/bindings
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
              # The proxy override names the image `podman load` installed
              # above, tag only: the digest default belongs to a machine with
              # a registry to ask, and this virtual machine has no network to
              # reach one. What runs here is pinned because Nix built it, not
              # because a digest could be fetched to confirm it.
              runSmoke =
                env:
                pkgs.lib.concatStringsSep " " (
                  [
                    "RAINVECTOR_BIN=${(binary pkgs "rainvector")}/bin/rainvector"
                    "SMOKE_PROXY_IMAGE=${proxyImageRef}"
                  ]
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
                + "${proxyImageRef} -c 'mkdir -p /v && chown 10001:10001 /v'"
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
      # Three shells, because the three workflows the repository supports need
      # toolchains of very different sizes. `nix flake check` evaluates all of
      # them for the current system and builds none: a shell is a place to work,
      # not a check. What the checks actually run is stated beside them below.
      devShells = forAllSystems (
        pkgs:
        {
          # Go for the product code — tools/check.sh, and every `go run` the
          # README shows — with the Python reference reader (h5py, pyproj) the
          # KNMI feasibility notes use beside it.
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
            ] ++ shellTools pkgs;
          };

          # The deployment workflows of ADR 0003: the chart check, and the two
          # host smokes that start a real deployment. The Go toolchain rides
          # along because compose-smoke.sh builds the CLI it drives unless told
          # where one already is. What a container runtime needs from the host
          # — /dev/fuse, a network stack, rootless subuid ranges, or the
          # privilege to run rootful — no shell can install; see
          # deploy/compose/README.md and deploy/helm/README.md.
          deploy = pkgs.mkShellNoCC {
            packages = with pkgs; [
              go_1_27
              git
              # The chart half: helm renders, kubeconform validates.
              kubernetes-helm
              kubeconform
              # The cluster half: kind builds it, kubectl drives it, and the
              # smoke drives both.
              kind
              kubectl
              # The runtime and the Compose front end the smokes ask for.
              podman
              podman-compose
              # The release cut asks the version tool, not a human, for the
              # next number (tools/release.sh).
              (gitversion pkgs)
              # The smokes speak HTTPS and S3 with these two, and issue their
              # own certificate with the second. The bucket smoke's permission
              # probes sign with `curl --aws-sigv4`, which works because this
              # curl was built with signing support; an operator's own curl on
              # PATH is not guaranteed to have it.
              curl
              openssl
            ] ++ shellTools pkgs;
          };
        }
        // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.isx86_64) {
          # The app build of tools/android-build.sh: the SDK, NDK, Gradle, JDK
          # and adb it pins, named by the variables it reads. Offered on
          # x86_64-linux only, because the pinned build-tools and platform-tools
          # are x86_64 binaries and NDK r27 carries no linux-arm64 host
          # toolchain — see the note above androidPackages.
          android = androidShell pkgs.stdenv.system;
        }
      );

      # The local test driver: `nix flake check` builds and tests the Go
      # module for the current system, runs the chart check on Linux, and runs
      # the compose smoke check on x86_64 Linux, where the deployment can boot a
      # real container runtime. It exits non-zero when a build, a test or the
      # deployment itself fails.
      #
      # Neither an Android check nor a cluster is in here, and neither because
      # of what it checks but of what it needs. ADR 0015 is the reasoning for the
      # Android half: its toolchain is Google's unfree downloads and its
      # dependency resolution needs the network, so the two Android checks are
      # asked for by name — `nix build
      # .#devShells.<system>.android.passthru.toolchainCheck` holds the pins,
      # `.#devShells.<system>.android.passthru.sourceBuildCheck` builds the app
      # over this checkout — instead of being paid for by every check run. And
      # `tools/helm-smoke.sh` installs the chart into a cluster that a build
      # sandbox has no network to boot: `checks.chart` is the half that can run
      # in one.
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
