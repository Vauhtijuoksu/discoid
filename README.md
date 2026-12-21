# discoid

A zero-dependency Go HTTP service that exposes an OIDC `/userinfo` endpoint backed by Discord's OAuth2 API.
It combines `/users/@me`, `/users/@me/guilds`, and `/users/@me/guilds/{id}/member` into standard `sub`, `preferred_username`, `name`, `email`, `email_verified`, `picture`, and `groups` claims.

## Endpoints

- `GET /userinfo` and `POST /userinfo` — requires `Authorization: Bearer <discord_access_token>` and returns OIDC UserInfo JSON with `Cache-Control: no-store`.
- `GET /healthz` — returns `200 OK` (`ok`).

## Configuration

`discoid` is configured exclusively through environment variables on the process or container (there is no config file or CLI flags).

### `GUILDS`

Required.

Comma-separated Discord guild IDs (numeric snowflakes) allowed to use `/userinfo` and queried for member roles via `/users/@me/guilds/{id}/member`.
Requires the `guilds` and `guilds.members.read` OAuth scopes on the client.
Users who do not belong to at least one listed guild, or who lack a verified Discord email, receive `403 Forbidden`.

### `LISTEN_ADDR`

Default: `127.0.0.1:8080`

HTTP bind address for `discoid`.
Use `:8080` when running as a standalone container or behind a Kubernetes `Service`.

### Running with environment variables

Multi-arch (`linux/amd64`, `linux/arm64`) images are published to `ghcr.io/vauhtijuoksu/discoid` (`main`, semver tags, and `sha-*`).

Container example (set the same variables under `env:` in a Kubernetes `Deployment` or sidecar):

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  -e LISTEN_ADDR=:8080 \
  -e GUILDS=111111111111111111 \
  ghcr.io/vauhtijuoksu/discoid:main
```

Local binary example:

```bash
LISTEN_ADDR=127.0.0.1:8080 GUILDS=111111111111111111 ./discoid
```

## Returned claims

```json
{
  "sub": "80351110224678912",
  "preferred_username": "nelly",
  "name": "Nelly",
  "email": "nelly@discord.com",
  "email_verified": true,
  "picture": "https://cdn.discordapp.com/avatars/80351110224678912/8342729096ea3675442027381ff50dfe.png",
  "groups": [
    "guild:111111111111111111",
    "role:111111111111111111:222222222222222222"
  ]
}
```

`name` falls back to `username` when Discord's `global_name` is empty.
`picture` is omitted when the user has no custom Discord avatar.

## Usage

### OIDC clients (e.g. OpenProject)

In the OIDC client, configure Discord's native OIDC endpoints (`issuer`, `authorization_endpoint`, `token_endpoint`, `jwks_uri`) and point `userinfo_endpoint` at `discoid`'s `/userinfo`.
Request scopes `openid identify email guilds guilds.members.read`.
On `discoid`, set `GUILDS` to the Discord server IDs permitted to authenticate and have their roles included in `groups`.

> [!IMPORTANT]
> Keep `discoid` on an internal network (sidecar localhost or cluster-internal Service with a `NetworkPolicy`), because `/userinfo` is a backchannel endpoint and public exposure lets unauthenticated callers consume Discord API rate limits.

### Tinyauth v5

Run `discoid` as a sidecar (default `LISTEN_ADDR=127.0.0.1:8080`, with `GUILDS` set in the sidecar's environment).
Add the callback URL `https://<your-tinyauth-host>/api/oauth/callback/discord` in the Discord Developer Portal, then configure Tinyauth:

```yaml
oauth:
  providers:
    discord:
      name: "Discord"
      clientId: "<discord-client-id>"
      clientSecretFile: "/secrets/discord-client-secret"
      authUrl: "https://discord.com/oauth2/authorize"
      tokenUrl: "https://discord.com/api/oauth2/token"
      userinfoUrl: "http://127.0.0.1:8080/userinfo"
      redirectUrl: "https://auth.example.com/api/oauth/callback/discord"
      scopes: "identify email guilds guilds.members.read"

apps:
  myapp:
    config:
      domain: "app.example.com"
    oauth:
      # Required when auth.acls.policy is "deny" so OAuth group rules are evaluated.
      whitelist: "/.*/"
      # Match any member of guild 111... or a specific role 222... in that guild.
      groups: "guild:111111111111111111"
```

Tinyauth forwards `groups` downstream in the `Remote-Groups` header for app-level checks.

> [!NOTE]
> Tinyauth snapshots `groups` into its session at login time, so guild or role revocations take effect when the session expires or the user logs out.

### Kubernetes

Standalone `Deployment` and cluster-internal `Service` (pin a release tag or digest in production):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: discoid
spec:
  replicas: 1
  selector:
    matchLabels:
      app: discoid
  template:
    metadata:
      labels:
        app: discoid
    spec:
      containers:
        - name: discoid
          image: ghcr.io/vauhtijuoksu/discoid:main
          env:
            - name: LISTEN_ADDR
              value: ":8080"
            - name: GUILDS
              value: "111111111111111111"
          ports:
            - name: http
              containerPort: 8080
          readinessProbe:
            httpGet:
              path: /healthz
              port: http
          livenessProbe:
            httpGet:
              path: /healthz
              port: http
          securityContext:
            runAsNonRoot: true
            runAsUser: 65532
            runAsGroup: 65532
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
---
apiVersion: v1
kind: Service
metadata:
  name: discoid
spec:
  selector:
    app: discoid
  ports:
    - name: http
      port: 8080
      targetPort: http
```

## Development

```bash
mise run test
mise run build
```
