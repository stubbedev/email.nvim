{
  perSystem =
    {
      inputs',
      lib,
      pkgs,
      self',
      ...
    }:
    let
      inherit (pkgs.stdenv.hostPlatform) isLinux;
    in
    {
      # Go's internal linker needs no Apple SDK, and libnotmuch is only a load command: a text
      # stub made from its header names the dylib Homebrew installs.
      packages = lib.optionalAttrs isLinux {
        email-engine-darwin-arm64 =
          pkgs.runCommand "email-engine-darwin-arm64"
            {
              nativeBuildInputs = [
                inputs'.devtools.packages.go
                pkgs.zig
              ];
              env = {
                GOOS = "darwin";
                GOARCH = "arm64";
                CGO_ENABLED = "1";
                GOFLAGS = "-mod=vendor -trimpath";
                CC = "zig cc -target aarch64-macos -fno-sanitize=undefined";
              };
            }
            ''
              export HOME="$TMPDIR" ZIG_GLOBAL_CACHE_DIR="$TMPDIR/zig" ZIG_LOCAL_CACHE_DIR="$TMPDIR/zig"
              mkdir -p sdk
              cp ${lib.getDev pkgs.notmuch}/include/notmuch.h sdk/
              major="$(sed -n 's/^#define LIBNOTMUCH_MAJOR_VERSION[[:space:]]*//p' sdk/notmuch.h)"
              symbols="$(grep -oE '\bnotmuch_[a-z_]+ \(' sdk/notmuch.h | tr -d ' (' | sort -u | sed 's/^/_/' | paste -sd,)"
              cat > sdk/libnotmuch.tbd <<EOF
              --- !tapi-tbd
              tbd-version: 4
              targets: [ arm64-macos ]
              install-name: /opt/homebrew/opt/notmuch/lib/libnotmuch.$major.dylib
              exports:
                - targets: [ arm64-macos ]
                  symbols: [ $symbols ]
              ...
              EOF
              export CGO_CFLAGS="-I$PWD/sdk" CGO_LDFLAGS="-L$PWD/sdk"
              cd ${../engine}
              go vet ./...
              go build -ldflags="-s -w -linkmode=internal" -o "$out/email-engine-darwin-arm64" ./cmd/email-engine
            '';
      };

      checks = lib.optionalAttrs isLinux {
        inherit (self'.packages) email-engine-darwin-arm64;
      };
    };
}
