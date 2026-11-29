# Security

Report a vulnerability to security@exfun.app (not a public issue). We answer within two working days.

Each release has its binaries' SHA256SUMS and their build provenance, attested by GitHub from this repository's
release workflow: `gh attestation verify fplus-linux-amd64 -R extrafunctional/fplus`. `fplus update` takes only a
newer vX.Y.Z than itself, over HTTPS from this repository's releases, and checks the binary against its SHA256SUMS.
`go install exfun.app/fplus/cmd/fplus@vX.Y.Z` is checked by the Go checksum database.
