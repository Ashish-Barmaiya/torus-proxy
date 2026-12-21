# Shutdown and termination

Torus gives ordinary HTTP requests up to 25 seconds to finish during the
first drain. **There is no application-wide exit deadline.** The supplied Compose
and systemd configurations allow 45 seconds for a managed stop. A supervisor
can interrupt unfinished requests, runtime cleanup or trace export at that limit.

## Stop Torus

Use the command for the deployment you started. Run Compose commands from
the repository root with the same project name and options used at startup.
These commands stop Torus alone, leaving other services running.

| Deployment | Action |
| --- | --- |
| [Foreground](native.md) | Press Ctrl+C in the Torus terminal. |
| [systemd](systemd.md) | `sudo systemctl stop torus` |
| [HTTP Compose](docker.md) | `docker compose -f docker/compose.full.yml stop torus` |
| [HTTPS Compose](docker.md) | `docker compose -f docker/compose.full-https.yml stop torus` |

The application listens for SIGINT and SIGTERM. After the first signal,
Torus unregisters its signal handler asynchronously. Another signal after
unregistration may terminate the process before cleanup finishes. Avoid
repeated signals when you want requests and traces to drain.

## What happens during a managed stop

1. The application cancels the configuration watcher and starts server
   shutdown. Pending reloads are dropped. An active reload may need the
   server to cancel requests before it can finish.
2. The server clears readiness and waits for any pending startup to settle.
   If an HTTP server exists, it closes listeners and attempts a graceful
   drain. An already dispatched request can still acquire its runtime.
3. If the first drain fails, Torus cancels request contexts and allows a
   second drain of up to 5 seconds. If that fails, it attempts to close
   active HTTP connections and retains the failure.
4. The server closes runtime admission and signals upgraded tunnels across
   all generations to close. It cancels the active generation's workers,
   waits for registered requests and workers, releases owned idle connections
   and waits for previous generations to retire.
   Concurrent shutdown callers wait for the same terminal result.
5. The application joins the server and watcher, closes the filesystem watch
   and gives tracing a fresh 5-second shutdown context.

The HTTP and tracing budgets apply to separate operations. Startup settlement,
runtime retirement and joining the watcher can extend the total time. A handler
or worker that ignores cancellation can hold shutdown open indefinitely.

An unexpected server or watcher exit also triggers application shutdown.
A failed configuration reload alone leaves the watcher running. If serving
fails and the server owns cleanup, it can close connections and retire runtimes
before the application observes the failure. The application reports serving
and cleanup errors together.

## HTTP/1.1 upgrades during reload and shutdown

A successful HTTP 101 upgrade creates a tunnel. A configuration reload
leaves established tunnels on their original runtime. New requests use
the replacement runtime as soon as Torus publishes it. An open tunnel can
keep the previous runtime alive and delay completion of the reload. The
watcher can still observe changes, but its next reload waits for retirement.

During shutdown, the ordinary HTTP drain excludes upgraded connections.
When that drain finishes, Torus cancels each remaining tunnel's upstream
request and closes its client connection, including tunnels on previous
runtimes. If the first drain times out, request cancellation can interrupt
tunnels earlier, during escalation.

**Tunnels have no separate grace period.** If ordinary requests have
already finished, a stop can disconnect clients immediately. Clients should
handle a transport disconnect and reconnect as appropriate. Torus does
not initiate a protocol-specific closing handshake.

## Check the external stop budget

Both full Compose files set `stop_signal: SIGTERM` and
`stop_grace_period: 45s` for Torus. The monitoring-only Compose file has no
Torus service. The supplied systemd unit sets `TimeoutStopSec=45s` and allows
SIGKILL escalation for the service control group.

Check the installed unit and the effective Compose configuration separately.
Repository changes alone do not update an installed unit or an existing container.

```sh
systemctl show torus -p TimeoutStopUSec -p KillSignal -p KillMode -p SendSIGKILL
docker compose -f docker/compose.full.yml config | grep -E 'stop_signal|stop_grace_period'
```

For HTTPS use `docker/compose.full-https.yml`. An external stop budget applies
when the supervisor initiates a stop. It does not cap an internal shutdown
triggered solely by a component failure.

## Diagnose a slow shutdown

For systemd, inspect `journalctl -u torus -n 100 --no-pager`. For Compose,
use `docker compose -f docker/compose.full.yml logs --tail=100 torus` with
the appropriate Compose file.

| Log message | Interpretation |
| --- | --- |
| `application shutdown started` | `trigger` records the supervisor's observation of `signal`, `server_exit` or `watcher_exit`. Concurrent events can make the underlying cause ambiguous. |
| `HTTP drain complete` | `attempt` and `elapsed_ms` describe the successful attempt. Attempt 2 follows cancellation. Check earlier warnings for the first failure. |
| `runtime retirement delayed` | A wait reached 5 seconds. For `active_runtime`, check requests and workers for the logged `generation`. For `previous_runtimes`, compare earlier reload and retirement records to identify outstanding generations. |
| `runtime retirement complete` | `active_ms` measures active retirement. `previous_ms` measures only the additional wait for older generations. |
| `watcher join delayed` | The watcher has taken another 5 seconds after server termination. Check for an unfinished reload. |
| `Torus shutdown complete` or `Torus failed` | The final record reports the outcome and any returned error. |

Delay warnings fire once per wait and do not abort cleanup. The final
`shutdown_ms` runs from the supervisor's observation through tracing cleanup.
It includes `watcher_wait_ms` and `tracing_shutdown_ms`. Do not add these
fields to the total. Early startup exits omit measurements for stages that
never ran. If the final record is missing, check the supervisor's termination
status before assuming cleanup completed.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Help or successful termination, including recovery from a plain first-drain deadline when later cleanup succeeds. |
| 1 | Startup, serving, watcher or cleanup failure. A non-timeout first-drain failure survives a successful retry. A second drain failure survives a successful forced close. |
| 2 | Command-line flag parsing failed. |

Forced termination by the operating system can bypass these application exit
codes and the final log record.
