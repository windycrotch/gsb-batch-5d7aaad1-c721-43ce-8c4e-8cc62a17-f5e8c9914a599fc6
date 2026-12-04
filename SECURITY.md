# Security policy

runbox starts as root, manages host firewall rules and runs untrusted CI jobs in
sandboxes, so isolation bugs matter. The security model (what is and isn't
protected, per runtime) is in [README.md](README.md), section "Security model".

## Reporting a vulnerability

Please **do not open a public issue** for a vulnerability. Report it privately
through GitHub's "Report a vulnerability" button (Security → Advisories) on this
repository. Include the version (`runbox -version`; 1.x also accepts the legacy
`gha-scaleset -version`), the runtime (`sysbox-runc`, `runc`, `host`) and a
reproduction if you have one.

We aim to acknowledge a report within 5 working days and to agree on a
disclosure date with you.

## Supported versions

Fixes go into the latest release. Before 1.0.0 there are no backports.
