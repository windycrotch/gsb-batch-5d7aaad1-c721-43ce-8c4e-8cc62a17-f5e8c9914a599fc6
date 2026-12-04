# auth-server
[![Build](https://github.com/reugn/auth-server/actions/workflows/build.yml/badge.svg)](https://github.com/reugn/auth-server/actions/workflows/build.yml)
[![PkgGoDev](https://pkg.go.dev/badge/github.com/reugn/auth-server)](https://pkg.go.dev/github.com/reugn/auth-server)
[![Go Report Card](https://goreportcard.com/badge/github.com/reugn/auth-server)](https://goreportcard.com/report/github.com/reugn/auth-server)

This project offers a toolkit for building and configuring a tailored authentication and authorization service.

`auth-server` can act as a proxy middleware or be configured in a stand-alone mode. It doesn't require any third-party software integration.
Leverage existing backend [storage repositories](internal/repository) for storing security policies or develop a custom one to suit your specific requirements.
For information on how to configure repositories using environment variables, refer to the [repository configuration](docs/repository_configuration.md) page.

> [!NOTE] 
> This project's security has not been thoroughly evaluated. Proceed with caution when setting up your own auth provider.

## Introduction
* **Authentication** is used by a server when the server needs to know exactly who is accessing their information or site.
* **Authorization** is a process by which a server determines if the client has permission to use a resource or access a file.

The inherent complexity of crafting an authentication and authorization strategy raises a barrage of immediate questions:

* Would it be beneficial to utilize separate services for authentication and authorization purposes?
* What is the process for creating access tokens, and who is tasked with this responsibility?
* Is it necessary to adapt our REST service to support an authorization flow?

The `auth-server` project aims to address these concerns by serving as a transparent authentication and authorization proxy middleware.

## Architecture
![architecture_diagram](docs/images/architecture_diagram_1.png)

1. The user requests an access token (JWT), using a basic authentication header:
    ```
    GET /token HTTP/1.1
    Host: localhost:8081
    Authorization: Basic YWRtaW46MTIzNA==
    ```

2. The proxy server routes this request to `auth-server` to issue a token.  
    Response body:  
    `{"access_token":"eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9...","token_type":"Bearer","expires_in":3600000}`

3. The user sends an authenticated request to the proxy server:
    ```
    GET /foo HTTP/1.1
    Host: localhost:8081
    Authorization: Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9...
    ```

4. Proxy invokes `auth-server` as an authentication/authorization middleware. In case the token was successfully authenticated/authorized, the request will be routed to the target service. Otherwise, an auth error code will be returned to the client.

## Installation and Prerequisites
* `auth-server` is written in Go (1.24+).
To install the latest stable version of Go, visit the [releases page](https://golang.org/dl/).

* Read the following [instructions](./secrets/README.md) to generate keys required to sign the token. Specify the location of the generated certificates in the service configuration file. An example of the configuration file can be found [here](config/service_config.yml).

* The following example shows how to run the service using a configuration file:
    ```
    ./auth -c service_config.yml
    ```

* To run the project using Docker, visit their [page](https://www.docker.com/get-started) to get started. Docker images are available under the [GitHub Packages](https://github.com/reugn/auth-server/packages).

* Install Docker to get started with the examples.

## Configuration

### Proxy Providers

The `proxy` setting in your configuration determines how `auth-server` parses incoming requests to extract the original method and URI. This is important when running behind a reverse proxy that may modify or forward request details via headers.

| Provider | Description | Headers Used |
|----------|-------------|--------------|
| `direct` | No proxy, use actual request values | None |
| `nginx` | Nginx with `auth_request` module | `X-Forwarded-Method`, `X-Forwarded-Uri` |
| `traefik` | Traefik with ForwardAuth middleware | `X-Forwarded-Method`, `X-Forwarded-Uri`, `X-Forwarded-Prefix` |
| `envoy` | Envoy with ext_authz filter | `X-Original-*`, `X-Envoy-Original-*`, `X-Forwarded-*` (priority order) |
| `haproxy` | HAProxy with external auth | `X-Forwarded-Method`, `X-Forwarded-Uri`, `X-Original-URI` |
| `kong` | Kong API Gateway | `X-Forwarded-Method`, `X-Forwarded-Path`, `X-Forwarded-Prefix` |

Example configuration:
```yaml
proxy: direct  # or nginx, traefik, envoy, haproxy, kong
```

### Rate limiting, white-list hot reload and graceful shutdown

The HTTP layer keeps one token bucket per source IP (`http.rate.tps` /
`http.rate.size`). Buckets are reclaimed when idle, so memory no longer grows
with the number of IPs that have ever connected:

* `runtime.rate-bucket-idle-ttl` (default `5m`) — a bucket with no request
  activity is eligible for removal.
* `runtime.rate-bucket-sweep-interval` (default `30s`) — how often the
  reclamation sweep runs.
* While a request is being processed its bucket is leased and pinned; the
  sweep never removes a bucket in concurrent use. When the IP returns after
  reclamation, a fresh bucket starts counting from zero.

The IP white list (`http.rate.white-list`, exact addresses and CIDR
networks) is reloadable at runtime without restarting the service:

* The configuration file passed with `-c/--config` is polled every
  `runtime.whitelist-reload-interval` (default `10s`). On Unix, `SIGHUP`
  triggers an immediate reload as well.
* A successful reload builds the new list and atomically swaps the active
  snapshot; new requests are judged against the new list immediately, while
  requests already in flight keep using the snapshot they loaded.
* If the file cannot be read, parsed or validated (including an invalid IP
  entry), the previous white list stays in service and the failure is logged.

On `SIGINT`/`SIGTERM` the service shuts down gracefully:

1. Background white-list polling and bucket-sweep workers are canceled and
   joined first, so no reload or reclamation runs during shutdown.
2. The listener is closed, stopping new connections.
3. In-flight requests are drained for `runtime.shutdown-drain-timeout`
   (default `15s`); requests finishing inside the window return normally.
4. Connections still active when the window expires are force-closed.

Durations accept Go duration strings (`250ms`, `30s`, `5m`) or a plain
number of seconds. See [config/service_config.yml](config/service_config.yml)
for the documented production sample and
[config/verify_service_config.yml](config/verify_service_config.yml) for a
fast-cycle sample tuned for local verification.

### Local verification

Run the unit/integration suite (the HTTP package covers bucket
re-counting after reclamation, white-list failure retention, concurrent
reload/request interleaving and shutdown draining):

```sh
go test ./...
go test -race ./...
```

For an end-to-end check against a running binary, the verification script
builds the service, generates a throwaway key pair with OpenSSL, starts it
with the fast-cycle sample and drives the reclamation and hot-reload
scenarios with `curl`:

```sh
scripts/verify_local.sh          # defaults to port 18081
scripts/verify_local.sh 19090    # optional port override
```

## Examples
Examples are available under the [examples](examples) folder.

### Traefik
Run `auth-server` as a [Traefik](https://docs.traefik.io/) ForwardAuth middleware:
```sh
cd examples/traefik
docker compose up -d
```

### Nginx
Run `auth-server` with [Nginx](https://nginx.org/) using the `auth_request` module:
```sh
cd examples/nginx
docker compose up -d
```

### Envoy
Run `auth-server` with [Envoy](https://www.envoyproxy.io/) using the `ext_authz` filter:
```sh
cd examples/envoy
docker compose up -d
```

## License
Licensed under the Apache 2.0 License.
