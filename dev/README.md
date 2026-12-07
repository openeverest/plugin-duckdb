# Plugin development with Tilt

## Prerequisites

- Docker
- kubectl
- Helm
- k3d
- Tilt

## Quick start

```bash
cp dev/.env.example dev/.env
make dev-up
```

The Tilt dashboard runs at <http://localhost:10350>. The Everest UI/API is
available at <http://localhost:8080> with the default credentials
`admin` / `admin`.

Set `INSTALL_DUCKLAKE=true` in `dev/.env` to install the DuckLake provider for
testing the plugin against DuckLake instances.

```bash
make dev-down       # stop Tilt and remove deployed resources
make dev-destroy    # also delete the local k3d cluster
```

To use an existing cluster, set `K8S_CONTEXT` and `DOCKER_REGISTRY_URL` in
`dev/.env`, then run `tilt up -f dev/Tiltfile` directly.

To develop against a locally built OpenEverest core, disable the released
chart install and use a different Tilt port:

```bash
INSTALL_OPENEVEREST=false tilt up -f dev/Tiltfile --port 10351
```
