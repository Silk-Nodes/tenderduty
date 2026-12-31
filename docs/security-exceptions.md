# Security exceptions

Advisories reported by `govulncheck ./...` or by Dependabot that are accepted rather than fixed, with the reason
and a date to look again. Anything not listed here blocks a release.

`make vulncheck` runs the scan and fails on anything reachable that is not listed below. The same script runs in
CI on every push and pull request and once a week, so a new advisory shows up as a failed run.

| Advisory | Module | Reason it is accepted | Review by |
|---|---|---|---|
| GO-2026-5932 | golang.org/x/crypto/openpgp | The package is flagged as unmaintained. tenderduty never handles PGP data. The only path to it is package initialisation: `cosmossdk.io/x/upgrade/types` pulls in the cosmos-sdk keyring, which imports `openpgp/armor`. No tenderduty code calls into it. The commit that removes the package from x/crypto (v0.58.1-0.20261009181718) moves it to a separate deprecated module that the SDK then requires anyway, so the bump changes nothing. Clears on its own when cosmos-sdk drops the import. | 2027-05-01 |
| GHSA-6gx8-r37x-4vw8 (CVE-2026-37236) | github.com/grpc-ecosystem/grpc-gateway v1.16.0 | The gateway's `ServeMux.ServeHTTP` rewrites the request method from an `X-HTTP-Method-Override` header. The fix is in v2.29.0 and the v1 module has no fixed release; cosmos-sdk and `cosmossdk.io/x/upgrade` require v1. tenderduty never serves a gateway. The module is linked because `cosmossdk.io/x/upgrade/types` imports its `runtime` package for generated code, and the dashboard and the exporter use `net/http` muxes. `go tool nm` on the built binary lists no `ServeMux` symbol from the module, so the affected code is not in it. Reported by Dependabot; govulncheck does not list it, so `make vulncheck` does not see it. Clears when the SDK moves to grpc-gateway v2. | 2027-05-01 |
