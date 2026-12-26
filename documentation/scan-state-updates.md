# Agent scan state updates

Coordinated callbacks require a nonempty scan ID matching `currentScan`.
The agent server compares the exact stored base64 value before replacing it,
using the same Lua `GET` comparison and `SET ... KEEPTTL` contract as go-api.
A failed comparison triggers a fresh read, identity check, lifecycle check, and
merge, bounded to eight attempts. Missing current scans are never recreated.
Store errors and malformed state fail closed.

A result counts only when this server process sent the scan command to that
agent, or when the agent is already in the scan's `dispatched_agents` roster and
has no final status. The second rule covers agents that finish a scan after the
server restarted.

When only DNS can match an agent to a scan target, its hostname and ID are looked up
at the same time, before the compare-and-set, with 1 second for both. If DNS gives no
answer, the server does not guess a host. Findings go to the primary IP address that
the agent reports. Without one, the server tries again for up to 2 minutes and then
marks the agent `failed` with a reason. If DNS answers but no host fits, that happens
at once. Scans without targets need no lookup.

Terminal or cancelling scans, disabled/terminal agent sub-scans, and already
terminal agent outcomes cannot be overwritten by late callbacks. Enabled
sub-scans must all finish before the overall scan finishes. Failure takes
precedence over cancellation; completion means every enabled sub-scan succeeded.
Callbacks arriving while the agent roster is `dispatching` retain their results
but cannot finish the sub-scan. The dispatch owner must seal the roster with a
conditional merge that preserves those early terminal results. The metadata
`dispatched_agents` roster retains every expected agent, including dispatch
failures represented by failed `agent_statuses` entries; the dispatch API may
still return successful dispatches separately. Unknown object
fields and other scanners' metadata are preserved.

After the authoritative update succeeds, `agent_scan:{scanID}` is updated with
its own compare-and-set. First creation uses `SET NX` and a one-hour TTL;
updates retain its existing TTL. The projection starts with all known dispatched
agents and combines terminal per-agent outcomes, so reversed callback order
cannot lose an agent or label a failure successful. Existing terminal or
cancelling projections are preserved. Other components writing these keys must
also use conditional updates/creation to avoid overwriting accepted results.

## Saving results

The server acknowledges a result after it is stored and merged, or after it is
refused for good because the scan or the agent's part of it has ended. While
Valkey is unavailable the server tries again for 2 minutes with growing delays.
Heartbeats keep flowing and the scan counts as active during that time. If the
result still cannot be saved it is not acknowledged. Agents that support
redelivery are then disconnected with `Unavailable`, so they reconnect and send
the result again. Older agents cannot resend it, and the supervisor ends their
part of the scan.

At most 32 results or 64 MiB per connection, and 256 MiB for all connections, are
saved at the same time. At a limit the server stops reading from the connection
until there is room. Nothing is lost and the connection stays open, but the
agent's next heartbeats wait as well. A scan whose result waits counts as active.

## Sending commands

The server waits up to 10 seconds to send a command. If the send had not started by
then, the agent never got the command and the reply is an ordinary failure. If it
had started, nobody can tell whether the agent got it. The server then ends the
connection and replies with `"success": false` and `"outcomeUnknown": true`. A
requester must not say that the command did not run, and must not repeat it by
itself. If the agent did run it, the output is still saved after it reconnects.
In a scan, the UI leaves such an agent `pending`, so its result still counts. If the
agent did not get the scan, the 90 second rule below ends its part.

## New connections

An agent has 10 seconds to send its first message, and at most 32 connections may
be waiting for theirs. When all places are taken, a new one replaces the oldest one
from the TCP connection, or else the address, that holds most of them. The replaced
one ends with `Unavailable`, and agents try again. A few silent senders therefore
cannot keep agents out. A flood from many addresses, or over many connections from
the agents' own address, still can, and agents that share one connection through an
HTTP/2 proxy are pushed out sooner. Use a firewall to limit who reaches the port.

## Ending scans that no agent will finish

The agent server checks `currentScan` every 5 seconds.

| Situation | Time limit | Outcome |
| --- | --- | --- |
| The agent is not connected, or is connected but no longer has the scan | 90 seconds without a break (`AGENT_SCAN_DISCONNECT_GRACE`, 10s to 1h) | agent `failed` |
| The agent still works on the scan | 6 hours after `started_at`, or after the server first saw the row (`AGENT_SCAN_MAX_DURATION`, 1m to 168h) | agent `failed` |
| The network part of a scan with agents is still `pending`, for example because the browser closed before the UI sent it, or the message was lost | 5 minutes without a break | network part `failed` with `metadata.submission_error` = `not_started`; agent results stay, and the scan ends once the agents have finished |
| The scan or its agent part is `cancelling`, or the scan ended while agents were unfinished | next check | unfinished agents `cancelled`, and the agent part too unless it already has a final status |
| The agent part is open but no agent has work left, for example because the browser closed while an older UI was dispatching | same as the disconnect grace period | settled from its rows, or `failed` when no agent was given the scan |

Both settings are Go durations such as `2m`. The server ignores an unusable value,
uses the default and logs a warning. Keep the grace period above 60 seconds: that
is the longest an agent waits between connection attempts.

So a scan whose agents are gone ends at most 95 seconds after the server notices.
A lost network connection is noticed within 50 seconds by gRPC keepalive. After a
server restart or a Valkey outage the 90 seconds start again, because agents
could not sign in before.

The 5 minutes for the network part start when the server first sees it `pending`, and
start again for a new scan and after a server restart or a Valkey outage. The status is checked again in the
same compare-and-set, so a scanner that starts in time wins. The scanner must not
set a network part with a final status back to `running`. Scans without an agent
part are never changed.

Each agent row gets a reason in `error`. The first final status of an agent stays:
a result that arrives later is acknowledged and ignored. Hosts and findings that
are already stored are never removed. A failed or malformed read changes nothing.

Agents that still work on a scan that ended, is being cancelled, was replaced or
was reset receive `CANCEL_SCAN`. So does an agent whose own part has already
failed or was cancelled. The message is repeated after 30 seconds if the agent
still lists the scan. Agents that predate `CANCEL_SCAN` finish the scan and their
result is ignored.

A scan command can wait in the queue while the scan changes. The server reads
`currentScan` before it sends the command, and refuses it when the scan was reset,
replaced, damaged, ended or is being cancelled, when the agent is not in
`dispatched_agents`, or when the agent's row already has a final status. While the
agent part is `dispatching` the agent may be missing from the list, because older
UIs write the list last. If Valkey cannot be read the command is sent; the
supervisor stops the agent later if the scan is no longer current.

`agent_scan:{scanID}` is compared with `currentScan` on every check and repaired
when another writer replaced it.

## Verification

- `go test -race ./internal/server`
- `go test -race ./...`
- `go vet ./...`
- The supervisor rules run on an injected clock: `go test -race ./internal/server -run Supervisor`
- Optional: `SIRIUS_TEST_VALKEY_ADDR=host:port go test -race ./internal/server -run TestAgentScanStateStoreIntegration`

The optional integration test uses only a fresh random expiring test key.
It never reads or changes `currentScan` or dispatches an agent command.
