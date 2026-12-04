<div align="center">
    <h1><code>openencoder</code></h1>
    <p><strong>Open Source Cloud Encoder for FFmpeg</strong></p>
    <p>A distributed and scalable video encoding pipeline to be used
    as an API or web interface using your own hosted or cloud infrastructure
    and FFmpeg encoding presets.
    </p>
    <p>⚠️ Currently functional, but a work-in-progress! Check back for updates!</p>
    <p>
        <a href="https://travis-ci.org/alfg/openencoder">
          <img src="https://travis-ci.org/alfg/openencoder.svg?branch=master" alt="Build Status" />
        </a>
        <a href="https://godoc.org/github.com/alfg/openencoder">
          <img src="https://godoc.org/github.com/alfg/openencoder?status.svg" alt="GoDoc" />
        </a>
        <a href="https://goreportcard.com/report/github.com/alfg/openencoder">
          <img src="https://goreportcard.com/badge/github.com/alfg/openencoder" alt="Go Report Card" />
        </a>
        <a href="https://hub.docker.com/r/alfg/openencoder/builds">
          <img src="https://img.shields.io/docker/automated/alfg/openencoder.svg" alt="Docker Automated build" />
        </a>
        <a href="https://hub.docker.com/r/alfg/openencoder">
          <img src="https://img.shields.io/docker/pulls/alfg/openencoder.svg" alt="Docker Pulls" />
        </a>
    </p>
</div>


## Features
* HTTP API for submitting jobs to a redis-backed FFmpeg worker
* FTP and S3 storage (AWS, Digital Ocean Spaces and Custom S3 Providers supported)
* Web Dashboard UI for managing encode jobs, workers, users and settings
* Machines UI/API for scaling cloud worker instances in a VPC
* Database stored FFmpeg encoding presets
* User accounts and roles


## Preview
![Screenshot](screenshot.png)    


## Development

#### Requirements
* Docker
* Go 1.11+
* NodeJS 8+ (For web dashboard)
* FFmpeg
* Postgres
* S3 API Credentials & Bucket (AWS or Digital Ocean)
* Digital Ocean API Key (only required for Machines API)

Docker is optional, but highly recommended for this setup. This guide assumes you are using Docker.


#### Setup
* Start Redis and Postgres in Docker:
```
docker-compose up -d redis
docker-compose up -d db
```

When the database container runs for the first time, it will create a persistent volume as `/var/lib/postgresql/data`. It will also run the scripts in `scripts/` to create the database, schema, settings, presets, and an admin user.

* Build & start API server:
```
go build -v && ./openencoder server
```

* Start the worker:
```
./openencoder worker
```

* Start Web Dashboard for development:
```
cd static && npm run serve
```

* Open `http://localhost:8081/dashboard` in the browser and login with `admin/password`.


See [Quick-Setup-Guide](https://github.com/alfg/openencoder/wiki/Quick-Setup-Guide-%5Bfor-development%5D) for full development setup guide.


## Testing

The cancel/restart state machine is covered by automated tests that drive the
real HTTP handlers (`api/server` via `registerRoutes` + JWT) and the real
worker entry (`(*worker.Context).SendJob`, including a real gocraft/work pool
over Redis). The shared rules live in `api/jobflow` and are enforced at the
database boundary by conditional, generation-fenced SQL in `api/data`.

```sh
# Pure rule/orchestration tests (no services needed):
go test ./api/jobflow/ -count=1

# Full suite: Postgres is used for real (the harness auto-starts the
# oe-test-pg container on 127.0.0.1:55433 when Docker is available and
# creates per-package databases from scripts/*.sql); Redis defaults to an
# in-process miniredis double. DB-backed tests skip if Postgres is absent.
scripts/run-tests.sh

# Optional: run the queue paths against the real Redis container:
docker compose -f docker-compose.test.yml up -d
OPENENCODER_TEST_REDIS_ADDR=127.0.0.1:6380 go test ./... -count=1
```

Environment overrides: `OPENENCODER_TEST_DSN` (external Postgres DSN),
`OPENENCODER_TEST_REDIS_ADDR` (real Redis), `OPENENCODER_TEST_NO_DOCKER=1`.


## API
See: [API.md](/API.md)


## Scaling
You can scale workers by adding more machines via the Web UI or API.

Currently only `Digital Ocean` is supported. More providers are planned.

See: [API.md](/API.md) for Machines API documentation.


## Documentation
See: [wiki](https://github.com/alfg/openencoder/wiki) for more documentation.


## Roadmap
See: [Development Project](https://github.com/alfg/openencoder/projects/1) for current development tasks and status.


## License
MIT
