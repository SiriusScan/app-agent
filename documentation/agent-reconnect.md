# When the agent loses its server

`sirius-agent server` keeps running when the connection to the Sirius server
ends, and connects again by itself. You do not need a supervisor that restarts
it after a server update or a network outage.

The process ends only when it is told to (Ctrl+C or SIGTERM, within 5 seconds)
or when its own settings can never work: an unknown `GRPC_TRANSPORT`, an invalid
server address, or a `GRPC_TLS_CA_FILE` that cannot be read at startup.

## What happens to running work

- Commands and scans keep running while the server is away. Commands run one
  after the other; up to 100 can wait.
- A finished result is kept in memory until the server confirms it, and is sent
  again after a reconnect. At most 8 results wait for confirmation at a time; the
  next ones follow as the server confirms them. A result is dropped, with a log
  line, after 15 minutes, or when more than 100 results or 64 MB are waiting.
  Results do not survive a restart of the agent.
- Every heartbeat tells the server which scans the agent is still working on. The
  server decides when a scan counts as failed because its agent is gone.
- When a scan is cancelled, the agent stops it and sends no result for it.

## Timing

| Situation | Next attempt |
| --- | --- |
| Network error, server stopped or restarting, token store unavailable | 0.5 to 1 s, doubling up to 30 to 60 s |
| The connection had been up for 60 s or more | starts again at 0.5 to 1 s |
| Token or enrollment rejected | 4.5 to 5.5 minutes |
| Another agent uses the same agent ID | 4.5 to 5.5 minutes |
| Server certificate cannot be verified | 4.5 to 5.5 minutes |

The delays are partly random so that many agents do not return at the same moment.
To skip a delay, restart the agent.

A server that disappears without closing the connection (power loss, dropped
network) is noticed within about a minute on Linux and within about 6.5 minutes on
other systems. A server that accepts the connection but does not answer is given
up after a minute.

## Log messages

The first message for a problem says what to do. While the problem lasts, each
retry logs one short line.

| Message | What to do |
| --- | --- |
| `Not connected to the server; reconnecting` | Nothing, if the server is being restarted. Otherwise check that it runs and that `SERVER_ADDRESS` and the port can be reached. |
| `The server rejected this agent's token` | See [Enroll an agent again](#enroll-an-agent-again). |
| `The server rejected the token in AGENT_AUTH_TOKEN` | Set a valid token and restart the agent. |
| `The server refused to enroll this agent` | The server already has a token record for this agent ID, or `AGENT_ENROLLMENT_CREDENTIAL` is missing or wrong. Restore the token file, or enroll the agent again. |
| `Another agent connected with the agent ID ...` | Two agents share one ID, often because a machine image was copied. Give each its own `AGENT_ID` and its own token file. |
| `Cannot verify the identity of the Sirius server` | Check the server address, the CA file, `GRPC_TLS_SERVER_NAME` and whether the certificate has expired. The agent sent neither its token nor any data. Never work around this by turning verification off. See [gRPC TLS](grpc-tls.md). |
| `Could not save the agent token` | Make the token file and its folder writable. Until then the token exists only in memory, and the server will reject the agent after a restart. The agent tries to save it again on every connection. |
| `Dropping a command result` | The server did not confirm the result. Run the command or scan again. |
| `The server refused a command result because it is too large` | The command is reported as failed. Older servers accept at most 4 MB. Update the server or scan with fewer templates. |
| `The running command did not stop in time` | Only during shutdown. The process ended without waiting for it. |

The agent reads `GRPC_TLS_CA_FILE` again for every connection, so a corrected file
is used at the next attempt without a restart.

## Enroll an agent again

The agent never enrolls again by itself after a rejection. Otherwise a revoked
agent could come back with a shared enrollment credential. An operator has to act
on both sides.

If the agent's record was lost by accident, for example because the Valkey data
was reset, restore the record from a backup. The running agent connects at its next
attempt with the token it already has.

To give the agent a new token:

1. Make sure the agent should have access, and that it is the only one with its
   agent ID.
2. Remove the old record on the server, if there is one: the key
   `agent_token:<agent ID>` in the Sirius Valkey database.
3. If the server requires an enrollment credential, the agent needs the same value
   in `AGENT_ENROLLMENT_CREDENTIAL`. If it is not set yet, set it and restart the
   agent after the next step.
4. Delete the token file on the agent. Its path is in the log message; by default
   it is `/data/.sirius-agent-token` or `~/.sirius-agent-token`.

At its next attempt, within 5.5 minutes, the running agent notices that the file is
gone, enrolls and stores the new token. You can also put a valid token into the
file instead of deleting it. This does not apply to `AGENT_AUTH_TOKEN`: the
environment of a running process cannot change, so it needs a restart.

Deleting an agent's record on the server does not lock the agent out for good:
whoever knows the enrollment credential can enroll that ID again. To prevent that,
also change `SERVER_ENROLLMENT_CREDENTIAL`. This rejects every agent that was
enrolled with the old value.

## Older versions

- **New agent, older server:** reconnecting works. Older servers send no status
  codes, so the agent recognises a rejection by its text. They do not notice two
  agents with the same ID, do not send scan cancellations, and accept results up to
  4 MB. After a server restart an older server confirms a late result but cannot
  match it to its command, so run that command or scan again.
- **Older agent, new server:** the agent still exits when the connection ends and
  needs a supervisor to restart it. Update the agent to get the behaviour described
  here.
