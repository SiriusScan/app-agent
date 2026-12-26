# Sirius Agent

[![Release](https://img.shields.io/github/v/release/SiriusScan/app-agent)](https://github.com/SiriusScan/app-agent/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/SiriusScan/app-agent)](go.mod)
[![License](https://img.shields.io/github/license/SiriusScan/app-agent)](LICENSE)

A template-based vulnerability detection agent for the Sirius scanning platform. The agent executes YAML-defined templates to detect software vulnerabilities, misconfigurations, and security issues on host systems.

## Features

- **Template-Based Detection**: YAML templates define vulnerability checks using a Nuclei-inspired DSL
- **Modular Architecture**: Pluggable detection modules (file hash, file content, version commands, scripts)
- **Cross-Platform**: Supports Linux, macOS, and Windows (amd64 and arm64)
- **Standalone Mode**: Run locally without server connectivity for rapid development and testing
- **Server Integration**: Connects to Sirius server via gRPC for centralized management
- **Automatic Reconnect**: Survives server restarts and network outages without losing running work
- **Template Repository**: Automatic template synchronization with versioning and integrity checks

## Installation

### Pre-built Binaries

Download the latest release for your platform from the [Releases](https://github.com/SiriusScan/app-agent/releases) page.

### Build from Source

```bash
# Clone the repository
git clone https://github.com/SiriusScan/app-agent.git
cd app-agent

# Build
go build -o sirius-agent ./cmd/sirius-agent

# Or use GoReleaser for all platforms
goreleaser build --snapshot --clean
```

## Quick Start

### CLI Mode (Local Execution)

Run a single template against the local system:

```bash
# Run a specific template
./sirius-agent template run ./templates/builtin/01-file-hash.yaml

# Run all templates discovered by the template manager
./sirius-agent template run-all

# Run all templates in a directory
./sirius-agent template run-all ./templates/builtin/

# List available templates
./sirius-agent template list

# Collect local inventory
./sirius-agent scan
```

### Server Mode (Default)

Connect to a Sirius server for centralized management. gRPC uses authenticated
TLS by default. Configure the server certificate/key and, for a private CA, the
agent trust bundle before connecting. See [gRPC TLS setup and upgrade guide](documentation/grpc-tls.md).

```bash
# 1) Verify binary
./sirius-agent version

# 2) Connect to a TLS server (SERVER_ADDRESS defaults to localhost:50051)
# For a private CA, first set GRPC_TLS_CA_FILE to its trusted public PEM bundle.
./sirius-agent

# 3) Optional: override via environment
SERVER_ADDRESS=localhost:50051 AGENT_ID=agent-001 ./sirius-agent

# 4) Optional: explicit server command
./sirius-agent server --address localhost:50051 --agent-id agent-001
```

The agent keeps running and reconnects by itself when the server goes away. See
[When the agent loses its server](documentation/agent-reconnect.md) for timing, log
messages and how to enroll an agent again.

## Project Structure

```
.
├── cmd/
│   ├── sirius-agent/      # Main agent binary
│   ├── agent/             # Legacy standalone entrypoint (deprecated)
│   ├── server/            # Sirius Engine server binary
│   ├── template-cli/      # Template management CLI tools
│   ├── test-discovery/    # Template discovery test harness
│   └── test-integration/  # Integration test harness
├── internal/
│   ├── agent/             # Agent core logic
│   ├── cmd/               # CLI command implementations
│   ├── commands/          # Agent commands (scan, sync, etc.)
│   ├── common/            # Shared utilities
│   ├── config/            # Configuration management
│   ├── modules/           # Detection modules
│   │   ├── filecontent/   # File content/regex matching
│   │   ├── filehash/      # File hash verification
│   │   └── versioncmd/    # Version command execution
│   ├── repository/        # Template repository management
│   ├── server/            # Server-side components
│   └── template/          # Template parsing and execution
├── proto/                 # Protocol Buffer definitions
├── templates/
│   ├── builtin/           # Built-in detection templates
│   └── examples/          # Example templates
├── testing/               # Integration test infrastructure
└── documentation/         # Project documentation
```

## Legacy Notice

`cmd/agent` is kept for backward compatibility. The canonical runtime and release target is `cmd/sirius-agent`.

## Template Format

Templates use a YAML-based DSL inspired by Nuclei:

```yaml
id: example-weak-password
info:
  name: Weak Password Detection
  author: security-team
  severity: high
  description: Detects common weak password patterns
  tags: [password, security, config]

detection:
  - type: file_content
    path: /etc/shadow
    regex: "root::\\$"

  - type: file_content
    path: /etc/passwd
    regex: "root::0:0"

test_strategy: |
  Check /etc/shadow and /etc/passwd for accounts without passwords.

remediation: |
  Set strong passwords for all system accounts.
```

See [documentation/README.template-architect-guide.md](documentation/README.template-architect-guide.md) for the complete template authoring guide.

### Validate a template repository

From the app-agent source checkout, pass the root of a local module checkout:

```bash
go run ./cmd/template-cli validate-repository /path/to/sirius-agent-modules
```

The validator reads `repository-manifest.json`, `templates/manifest.json`, and
the recursively listed `.yaml` and `.yml` template files. It reports missing
and unlisted files, invalid detection steps, duplicate IDs, and manifest drift
with repository-relative paths. It exits with status 1 for validation errors
and 0 on success. It needs no Valkey or remote service and does not execute
templates or scripts.

Engine imports use the same validator. The engine checks the complete
checkout before writing to the catalog and stores the exact bytes that
passed validation. Validation errors keep the previous catalog available
and mark the sync as failed. An active custom template takes precedence
over an incoming standard template with the same ID. A standard record is
committed atomically on the standalone Valkey database only if the catalog
metadata still matches what the importer read and the custom key is absent.

| Template manifest `format_version` | Checksum, size, and ID policy |
| --- | --- |
| Omitted or `1` | Missing checksums and the published legacy placeholders produce warnings. Any other declared SHA-256 checksum must be well formed and match the exact file bytes. A declared size must match. Absent YAML IDs may inherit the manifest ID. |
| `2` | Each entry requires its exact byte size, lowercase `sha256:<64 hex characters>` checksum, and a YAML ID matching the declared ID. |

`format_version` is separate from the manifest's release `version`. Both
formats preserve the author, version, and severity fallbacks from the manifest
and the parser's detection defaults. Template paths are relative to
`templates/`, with forward slashes. The command accepts regular files up to
1 MiB per template and 8 MiB per manifest.

## Configuration

| Environment Variable | Description                                                                    | Default                       |
| -------------------- | ------------------------------------------------------------------------------ | ----------------------------- |
| `SERVER_ADDRESS`     | Agent gRPC server address (agent mode) / server bind address (server process) | `localhost:50051` or `:50051` |
| `GRPC_TRANSPORT` | gRPC transport: `tls` or explicit local-only `insecure-loopback` | `tls` |
| `GRPC_TLS_CERT_FILE` | Server PEM certificate chain | required for server |
| `GRPC_TLS_KEY_FILE` | Server PEM private key | required for server |
| `GRPC_TLS_CA_FILE` | Agent CA bundle, replacing OS roots when set | OS trust roots |
| `GRPC_TLS_SERVER_NAME` | Expected server certificate DNS name override | server address hostname/IP |
| `AGENT_ID`           | Unique agent identifier                                                        | hostname                      |
| `HOST_ID`            | Host record identifier                                                         | `AGENT_ID`                    |
| `API_BASE_URL`       | Backend REST API URL                                                           | `http://<host>:9001`          |
| `SIRIUS_API_KEY`     | Service API key used to submit scan results to Sirius API (`X-API-Key`)       | _(required for API submit)_   |
| `POWERSHELL_PATH`    | PowerShell path override                                                       | auto-detect                   |
| `ENABLE_SCRIPTING`   | Enable script execution                                                        | `true`                        |
| `AGENT_AUTH_TOKEN`   | Auth token; takes precedence over the token file and is read only at startup   | empty                         |
| `AGENT_TOKEN_FILE`   | Token file location                                                            | `/data/.sirius-agent-token`*  |
| `AGENT_TEMPLATE_SYNC_INTERVAL` | Server periodic template repository sync interval (Go duration; `0` disables) | `1h`                          |
| `AGENT_TEMPLATE_AUTO_SYNC` | Server toggle for periodic template repository sync (`false` disables for air-gapped installs; startup sync is unchanged) | `true`                        |
| `LOG_LEVEL`          | Logging verbosity                                                              | `info`                        |

\* Falls back to `~/.sirius-agent-token` when `/data` is unavailable.

## Development

### Prerequisites

- Go 1.23+
- Protocol Buffers compiler (protoc)
- GoReleaser (for releases)

### Running Tests

```bash
# Unit tests
go test ./...

# Integration tests (requires Docker)
cd testing && make test
```

### Building

```bash
# Development build
go build -o sirius-agent ./cmd/sirius-agent

# Release build with version info
go build -ldflags "-X main.version=v1.0.0" -o sirius-agent ./cmd/sirius-agent

# Cross-platform builds
goreleaser build --snapshot --clean
```

## Documentation

- [Template Architect Guide](documentation/README.template-architect-guide.md) - How to write detection templates
- [When the agent loses its server](documentation/agent-reconnect.md) - Reconnecting, log messages and re-enrollment
- [Agent Commands Reference](documentation/AGENT-COMMANDS-REFERENCE.md) - CLI command documentation
- [Risk Scoring](documentation/RISK-SCORING.md) - Vulnerability severity and scoring
- [PRD](documentation/agent_template_system_PRD.md) - Product requirements document

## Contributing

1. Fork the repository
2. Create a feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## License

This project is part of the Sirius Security Platform. See [LICENSE](LICENSE) for details.

### Agent enrollment

For a shared Community enrollment credential, configure the server with
`SERVER_ENROLLMENT_CREDENTIAL` and the agent with the same value in
`AGENT_ENROLLMENT_CREDENTIAL`, using your existing secret store. The credential
is sent only on a tokenless initial connection over the configured gRPC
transport. The server issues a token once; the agent persists it and uses that
for subsequent connections. Changing or removing the configured credential
rejects reconnects for tokens issued under it. Existing tokens without a
credential reference retain their prior behavior. With no server credential,
Community's legacy global enrollment behavior remains available.

The public `enrollment.Authorizer` interface permits an embedding to validate
other credential types and return an opaque subject and non-secret credential
reference. The server checks a nonempty reference on every reconnect; admission
backend errors deny access. An embedding can construct the server via `agentserver.New` and call
`SetEnrollmentAuthorizer` before serving streams. The
raw credential is never stored as token attribution or logged by this code.
The caller is responsible for authorizing use of the resulting subject.
