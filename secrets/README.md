# Secrets

The auth-server signs JWTs with an RSA private key and verifies them with the
matching public key. The paths are configured under `secret` in the service
configuration (defaults: `secrets/privkey.pem` and `secrets/cert.pem`).

The PEM files are intentionally not committed (see `.gitignore`). Generate a
key pair for local development with OpenSSL:

```sh
mkdir -p secrets
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout secrets/privkey.pem \
  -out secrets/cert.pem \
  -days 365 \
  -subj "/CN=auth-server-local"
```

The `scripts/verify_local.sh` end-to-end verification script performs this
automatically when the files are missing.

The Go test suite generates ephemeral RSA keys in memory, so `go test ./...`
does not require any files in this directory. The Docker examples mount the
host `./secrets` directory into `/app/secrets`; committing this README keeps
the directory present in the build context for `COPY ./secrets ./secrets`.
