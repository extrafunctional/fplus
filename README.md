# fplus

The command line of [f+ DST](https://exfun.app): deterministic simulation testing for your own tests. It builds and
pushes an image of your tests, starts jobs, and reads their results through the HTTPS API (https://exfun.app/api.md).
Apache-2.0, Copyright 2026 Extrafunctional. What it sends, where it is kept and how to delete it: https://exfun.app/privacy and section 0 of
https://exfun.app/dst.md. It sends no telemetry.

## Install

With Go (the Go checksum database vouches for the source):

    go install exfun.app/fplus/cmd/fplus@latest        # or @vX.Y.Z

Or a release binary, its checksum and provenance checked:

    v=vX.Y.Z f=fplus-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
    for x in $f SHA256SUMS; do curl -fsSLO https://github.com/extrafunctional/fplus/releases/download/$v/$x; done
    grep " $f\$" SHA256SUMS | shasum -a 256 -c && gh attestation verify $f -R extrafunctional/fplus && install -m 755 $f ~/.local/bin/fplus

`fplus update` takes a newer release and checks it against its SHA256SUMS.

## Build and test

    go test ./...
    ./build.sh dist vX.Y.Z   # the release binaries and SHA256SUMS: the same tag and Go give the same bytes
