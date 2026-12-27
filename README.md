# SubOver

SubOver is a lightweight proxy that brings "Listen here" to Subsonic-compatible servers like Navidrome. Start an album on your laptop, pick it up on another device, and SubOver hands over the queue, the track, and the exact position while the first device pauses.

## Key Features

* **Playback Handoff**: Move the full queue and current position from one device to another
* **Independent Devices**: Every device keeps its own playback, and nothing moves until you ask for it
* **Instant Updates**: Devices are notified right away when their playback is taken over
* **Works With Your Current Clients**: All other requests are passed through, so clients without handoff support keep working as usual
* **Survives Restarts**: Sessions are kept in a small state file, no database needed
* **No Stored Credentials**: Logins are always checked by your own server
* **Single Binary**: Written in Go without any external dependencies

## How It Works

```
SubTUI (laptop)  ──┐
SubTUI (desktop) ──┼──>  SubOver  ──>  Navidrome
Other clients    ──┘
```

Clients connect to SubOver instead of directly to your server. Handoff needs support in the client:

| Client                                          | Handoff                              |
|-------------------------------------------------|--------------------------------------|
| [SubTUI](https://github.com/MattiaPun/SubTUI)   | Yes                                  |
| Other Subsonic clients                          | No, but everything else keeps working |

Want to add support to your own client? Check out the **[protocol documentation](./docs/protocol.md)**.

## Installation

### Docker Compose

```bash
git clone https://github.com/MattiaPun/SubOver.git && cd SubOver
SUBOVER_UPSTREAM=http://192.168.1.10:4533 docker compose up -d
```

Or run it next to Navidrome:

```yaml
services:
  navidrome:
    image: ghcr.io/navidrome/navidrome:latest
    user: "1000:1000"
    volumes:
      - ./navidrome:/data
      - /path/to/music:/music:ro
    restart: unless-stopped

  subover:
    image: ghcr.io/mattiapun/subover:latest
    user: "1000:1000"
    depends_on:
      - navidrome
    ports:
      - "4534:4534"
    environment:
      SUBOVER_UPSTREAM: http://navidrome:4533
    volumes:
      - ./subover:/data
    restart: unless-stopped
```

Create the `navidrome` and `subover` folders before the first start. Otherwise Docker creates them as root and the containers can't write to them.

### Other Methods

| Method           | How                                                                                  |
|------------------|--------------------------------------------------------------------------------------|
| **Binary**       | Download it for Linux, macOS or FreeBSD from the [releases page](https://github.com/MattiaPun/SubOver/releases) |
| **Go Toolchain** | `go install github.com/MattiaPun/SubOver@latest`                                     |
| **From Source**  | `git clone https://github.com/MattiaPun/SubOver.git && cd SubOver && go build -o subover .` |

`go install` names the binary `SubOver`.

Once it's running, set the server URL in your clients to `http://<your-host>:4534` and log in with your usual account.

## Configuration

SubOver is configured with environment variables:

| Variable                | Default  | Description                                                                  |
|-------------------------|----------|------------------------------------------------------------------------------|
| `SUBOVER_UPSTREAM`      | required | URL of your Subsonic server                                                  |
| `SUBOVER_LISTEN`        | `:4534`  | Address to listen on                                                         |
| `SUBOVER_STATE_FILE`    | none     | File to keep sessions in, `/data/state.json` in Docker. Memory only if empty |
| `SUBOVER_OWNER_TIMEOUT` | `30s`    | Time without a sign of life before a device counts as offline                |
| `SUBOVER_LOG_LEVEL`     | `info`   | `debug`, `info`, `warn` or `error`                                           |

## Server Support

SubOver is tested with Navidrome 0.66.0. It should work with other OpenSubsonic servers too, since it falls back to the classic queue endpoints when `indexBasedQueue` or `playbackReport` is missing. If you try one, let me know how it goes!

## Security

* SubOver doesn't do TLS. Put it behind a reverse proxy like Caddy or Traefik if you expose it to the internet.
* Don't add SubOver to Navidrome's trusted sources for external authentication. Client headers are passed through, so anyone could log in as any user.

## Contributing

Contributions are welcome! There are several ways to help:

- **Feature Requests** — Open an [issue](https://github.com/MattiaPun/SubOver/issues) to suggest new features or improvements
- **Client Support** — Add handoff to your favorite client using the [protocol documentation](./docs/protocol.md)
- **Code Contributions** — Fork the repo, make your changes, and submit a pull request. Please use [Conventional Commit Messages](https://www.conventionalcommits.org/en/v1.0.0/)

## Sponsor

If you enjoy using SubOver, please consider [sponsoring](https://github.com/sponsors/MattiaPun) the project to support its development.

## License

Distributed under the MIT License. See `LICENSE` for more information.
