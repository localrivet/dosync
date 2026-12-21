# Swap: a new version without a gap

By default DOSync removes the old container and starts the new one, so a service is away for a few seconds. With the
label `dosync.swap=true` it does this instead:

1. Check that the service can run twice, and try the change of the compose file on a copy.
2. Download the new version. The old one keeps running.
3. Start the new version beside the old one and wait until its healthcheck says `healthy`.
4. Let both run for a moment (`drain`), and look at the new one once more.
5. Write the new tag into the compose file and stop the old version. It gets `stop_grace_period` to finish.

If anything fails before step 5, the new version is removed and the old one carries on. A version that was not healthy is
not tried again until there is a newer one, the service changes in the compose file, or DOSync restarts. Services without
the label are updated as always.

```yaml
name: shop # needed: the name of the running project

services:
  app:
    image: ghcr.io/me/shop:main-1
    stop_grace_period: 30s
    healthcheck: # needed, here or in the image
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://localhost:8080/health"]
      interval: 5s
      start_period: 20s
    labels:
      dosync.swap: "true"
      dosync.swap.timeout: 2m # how long the new version may take to become healthy (this is the default)
      dosync.swap.drain: 10s # how long both run before the old one is told to stop (this is the default)

  proxy: # holds the ports, because two copies of app cannot
    image: caddy:2-alpine
    container_name: shop_proxy # see below
    volumes: ["/srv/shop/Caddyfile:/etc/caddy/Caddyfile:ro"] # the full path on the host
    ports: ["80:80", "443:443"]
    labels: ["dosync.skip=true"]
```

```caddyfile
shop.example {
	reverse_proxy {
		dynamic a app 8080 {
			refresh 1s
		}
		lb_try_duration 10s
	}
}
```

## What the service needs

- **A proxy in front that looks the service up again.** Docker gives the name `app` to both copies, also while the new one
  is still starting. The app should open its port only when it is ready, as the example expects, or the proxy must check
  health itself (Traefik does).
- **Two versions at once.** The old version must still work after the new one has changed the database.
- **Memory for two copies** for a short time.
- **Every `env_file` in the compose file mounted into DOSync's container** at the same path, also those of other services.

- **A `container_name` like `shop_proxy` for the other services**, or `skip: true` for them in `dosync.yaml`. As always,
  DOSync takes a service for missing, and starts it, if no container is called `proxy` or `..._proxy`. The label
  `dosync.skip` accepts `true`/`yes`/`on`/`1` to skip; `false`/`no`/`off`/`0` mean update even if `dosync.yaml` says skip;
  any other value is ignored with a warning.

- **The same Compose version for commands you type.** If the host has another version of Docker Compose than DOSync's
  container, `docker compose up -d` can recreate containers though nothing changed. This is so without the swap, too.

DOSync refuses the swap, says why, and touches nothing if the service has a `container_name`, a fixed host port,
`network_mode: host`, a fixed address, a data volume without a name, Traefik labels that differ from the running ones (repeat those that come from the image), or
a writable volume. Two copies of a database on the same files destroy it. If the app is made to share its
volume, for example a folder with uploads, say so with `dosync.swap.shared-volumes=true`.

It does not work together with `SYNC_ROLLING_UPDATE=true`; there the service is left alone.

## Trying it

`go test -tags docker -v -timeout 20m ./test/swap` runs the whole thing with real containers: good and broken versions under
load, edited networks, and DOSync killed half way.
