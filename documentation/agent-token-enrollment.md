# Agent token enrollment

`ConnectStream` authenticates before registering or welcoming an agent. A missing
authentication store, failed read, or failed token write rejects the connection.
Only a typed `store.ErrKeyNotFound` means an agent ID is available for enrollment.
Any existing value, even malformed metadata, reserves that ID.

New token records are created with atomic `SET NX`. If concurrent connections
observe the same missing ID, exactly one can create its token; losing connections
must reconnect with the established token. There is no unconditional-write
fallback for custom stores without `store.ValueCreator`.

Returning connections validate their token and receive no replacement token.
The optional last-seen refresh uses compare-and-set against the exact record read,
so it cannot restore a deleted token or overwrite a concurrent replacement.
Custom stores without compare-and-set skip that metadata refresh.

A failed or uncertain enrollment acknowledgement is not rolled back: the write
may have succeeded. A later tokenless connection must not overwrite or recover
an existing token. Recovery of a lost enrollment token requires a separate,
authorized administrative workflow, not automatic re-enrollment.

## What the agent is told

| gRPC code | Cause |
| --- | --- |
| `Unauthenticated` | the token is unknown, does not match, or its stored record is damaged; or the agent ID is enrolled and no token was sent |
| `PermissionDenied` | the enrollment credential was refused or has been revoked |
| `Unavailable` | the server could not read or write its token store, or is stopping. This is not a rejection |
| `Aborted` | another connection signed in with the same agent ID |

The agent receives a short reason. The server log has the details under
`Agent token authentication failed`. Tokens are never logged.

## When a token is rejected

An agent whose token is rejected keeps running and retries slowly. It does not
enroll again by itself, and the server does not replace the record. The agent ID
is only a name that any host can send. If a rejected agent could enroll again
automatically, any host that reaches the gRPC port could take over an existing
agent and receive the commands meant for it. A person has to confirm that the
host is the right one.

The token for an agent is kept in Valkey under `agent_token:<agent ID>`. Only an
administrator of the Sirius installation, someone who may already run commands on
the host of the engine and Valkey, should remove it. There is no API for this.

1. Find the agent ID and the cause in the engine log.
2. If two hosts use the same agent ID, give each its own `AGENT_ID` and stop here.
3. Confirm on the host itself that this is the machine you expect.
4. Check whether the server has a record. Use `EXISTS`, not `GET`, which prints
   the token:

   ```sh
   docker exec sirius-valkey valkey-cli EXISTS "agent_token:web-01"
   ```

5. If the answer is `1`, remove the record. This revokes the token, also for a
   copy of it on another host:

   ```sh
   docker exec sirius-valkey valkey-cli DEL "agent_token:web-01"
   ```

   If the answer is `0`, the record was lost, for example because Valkey was
   reset. There is nothing to remove on the engine side.
6. On the agent's host, stop the agent, delete its token file (`AGENT_TOKEN_FILE`,
   by default `/data/.sirius-agent-token` or `~/.sirius-agent-token`) and unset
   `AGENT_AUTH_TOKEN` if it is set.
7. If the server has `SERVER_ENROLLMENT_CREDENTIAL`, set the same value as
   `AGENT_ENROLLMENT_CREDENTIAL` on the agent.
8. Start the agent. It enrolls as a new agent and stores a new token. Do this
   right after step 5, because the ID is free until then.

For `PermissionDenied` on an agent that already had a token, the shared enrollment
credential was changed or removed, which revokes every token issued under the old
one. Restore the credential, or follow the steps above for each agent.

Removing the record does not end a connection that is already open. Restart the
engine if the agent must be cut off at once.

## SDK and verification

These changes require the matching local `go-api` changes, including typed missing
keys, atomic create, and the compare-and-set capability. Use a development Go
workspace containing both repositories. A release must publish the SDK changes
and update the app-agent SDK dependency before building outside that workspace.
No dependency version has been guessed or published by this change.

Focused checks (from the parent workspace with `GOWORK` set):

```sh
env -u SIRIUS_TEST_VALKEY_ADDR -u SIRIUS_AGGREGATION_TEST_DSN \
  go test -race -count=10 ./minor-projects/go-api/sirius/store ./minor-projects/app-agent/internal/server
go test -run '^$' ./minor-projects/go-api/... ./minor-projects/app-agent/...
```

The enrollment tests use only fake credentials, fake streams, and in-memory
stores. The concrete Valkey adapter test uses `net.Pipe` to verify `SET NX`, nil
replies, and error handling without a listener or a live storage service.
