# nest2rtsp

`nest2rtsp` is a small, single-camera service that receives a Nest camera's
H.264/Opus WebRTC stream through the Google Smart Device Management (SDM) API
and republishes it as an unauthenticated RTSP stream. It forwards the camera's
RTP media without transcoding.

The RTSP listener stays available while the camera reconnects. The service
refreshes OAuth access tokens, extends SDM stream sessions when possible, and
reconnects with capped backoff after interruptions.

> **Security:** RTSP has no authentication or encryption. Keep it on a trusted
> network and restrict access with your firewall. The OAuth refresh token and
> client secret grant access to your Google account; store them as secrets and
> never commit them.

## Requirements

- A Google Device Access project and an OAuth client authorized for the
  `sdm.service` scope.
- An OAuth refresh token for the Google account linked to the Device Access
  project.
- A Nest camera that supports the SDM `CameraLiveStream` trait and WebRTC.
- Docker, or Go 1.25 or later to build from source.
- A network path for WebRTC UDP traffic between the container/host and camera.

Complete Google's [Device Access authorization
steps](https://developers.google.com/nest/device-access/authorize) and
[OAuth setup](https://developers.google.com/nest/device-access/authorize#oauth_client_id).
The `DEVICE_ID` value is the final component of the SDM device resource name,
not the complete `enterprises/.../devices/...` path.

This application uses direct WebRTC ICE connectivity and Google STUN. It does
not provide a TURN relay. Allow outbound HTTPS (TCP 443) for Google APIs and
allow the configured UDP ICE port range through the host firewall and any
network firewalls. NATs or networks that block direct UDP may prevent the
camera connection.

## Configuration

Set these environment variables on the container:

| Variable        | Required | Default | Description                                                 |
| --------------- | -------: | ------- | ----------------------------------------------------------- |
| `CLIENT_ID`     |      Yes | —       | Google OAuth 2.0 client ID.                                 |
| `CLIENT_SECRET` |      Yes | —       | Google OAuth 2.0 client secret.                             |
| `PROJECT_ID`    |      Yes | —       | Google Device Access project ID.                            |
| `REFRESH_TOKEN` |      Yes | —       | OAuth refresh token authorized for the `sdm.service` scope. |
| `DEVICE_ID`     |      Yes | —       | Device ID from the SDM device resource name.                |
| `RTSP_ADDRESS`  |       No | `:8554` | RTSP listen address inside the container.                   |
| `ICE_PORT_MIN`  |       No | `50000` | First local UDP port available for WebRTC ICE.              |
| `ICE_PORT_MAX`  |       No | `50100` | Last local UDP port available for WebRTC ICE.               |

The RTSP path is `/camera`, so the default stream URL is
`rtsp://<host>:8554/camera`. RTSP clients should use RTP interleaved over TCP
(for example, FFmpeg's `-rtsp_transport tcp`).

The ICE UDP range must be published or otherwise reachable on the same ports
used inside the container. If changing `ICE_PORT_MIN` or `ICE_PORT_MAX`, update
the container port mappings and firewall rules to match. `EXPOSE` in the
Dockerfile is documentation only; it does not publish ports.

## Run with Docker Compose

Create your own Compose file; this repository intentionally does not ship a
Compose file or an environment file containing credential placeholders. Create
a local `.env` file with the five required values from the configuration table,
then reference it from your Compose service:

```yaml
services:
  nest2rtsp:
    image: ghcr.io/jpbberry/nest2rtsp:latest
    restart: unless-stopped
    env_file:
      - .env
    ports:
      # Loopback-only RTSP. Change 127.0.0.1 only if LAN access is intended.
      - "127.0.0.1:8554:8554/tcp"
      - "50000-50100:50000-50100/udp"
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    read_only: true
```

Save the Compose file and `.env` in the same directory, then run:

```sh
docker compose up -d
docker compose logs -f nest2rtsp
```

Connect locally with `rtsp://127.0.0.1:8554/camera`. To allow RTSP clients on
another trusted machine, bind TCP 8554 to a reachable interface and restrict
access with your firewall. Do not expose this unauthenticated endpoint to the
public internet.

## Run on Kubernetes

Direct ICE needs the camera to reach the pod's UDP sockets. A straightforward
Kubernetes deployment uses `hostNetwork`, so the container's ICE ports are
available directly on the node without creating a Service with 101 UDP port
entries. This dedicates the selected node ports to one replica; do not scale
this Deployment above one replica. Ensure the node firewall allows the UDP
range. `hostNetwork` exposes the listener on the node's network interfaces, so
restrict TCP 8554 at the node firewall as well.

Create a Kubernetes Secret from a **local** environment file containing the five
required variables (and any optional overrides). Prefer your cluster's secret
manager for production; do not commit the file or a Secret manifest with real
credentials:

```sh
kubectl create secret generic nest2rtsp --from-env-file=.env
```

Apply a Deployment like this, replacing the image tag with a published version:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nest2rtsp
  labels:
    app.kubernetes.io/name: nest2rtsp
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: nest2rtsp
  template:
    metadata:
      labels:
        app.kubernetes.io/name: nest2rtsp
    spec:
      containers:
        - name: nest2rtsp
          image: ghcr.io/jpbberry/nest2rtsp:v1.0.0
          imagePullPolicy: IfNotPresent
          envFrom:
            - secretRef:
                name: nest2rtsp
          ports:
            - name: rtsp
              containerPort: 8554
              protocol: TCP
---
apiVersion: v1
kind: Service
metadata:
  name: nest2rtsp
spec:
  type: ClusterIP
  selector:
    app.kubernetes.io/name: nest2rtsp
  ports:
    - name: rtsp
      port: 8554
      targetPort: rtsp
      protocol: TCP
```

The Service provides RTSP to other workloads in the cluster at
`rtsp://nest2rtsp:8554/camera`. For a client outside the cluster, use the
node's reachable IP and port 8554, or add an appropriate TCP ingress/load
balancer. The WebRTC UDP range is not carried by this Service: with
`hostNetwork`, allow UDP `50000-50100` directly to the node. If the image is
private in GHCR, configure an `imagePullSecret`; public package access is
simpler for deployments that do not need private images.

## Image publishing

The GitHub Actions workflows test the Go package and build the container. Pushes
to `main` publish Linux `amd64` and `arm64` images to
[`ghcr.io/jpbberry/nest2rtsp`](https://github.com/jpbberry/nest2rtsp/pkgs/container/nest2rtsp).
The main-branch image is tagged only with its full commit SHA. Publishing a
GitHub Release publishes both the release tag and `latest`.

- `ghcr.io/jpbberry/nest2rtsp:<commit-sha>` identifies a push to `main`.
- `ghcr.io/jpbberry/nest2rtsp:v1.0.0` and `ghcr.io/jpbberry/nest2rtsp:latest`
  are published when the `v1.0.0` GitHub Release is published.

To publish a release image, create a GitHub Release (for example, with the
GitHub CLI):

```sh
gh release create v1.0.0 --generate-notes
```

GitHub may create the GHCR package as private on its first publish. Change the
package visibility to public in the package settings if you want unauthenticated
image pulls.

## Build and test locally

The Docker build runs `go test ./...` before compiling the image:

```sh
docker build -t nest2rtsp:local .
```

Or, with Go installed:

```sh
go test ./...
go build -o nest2rtsp .
```
