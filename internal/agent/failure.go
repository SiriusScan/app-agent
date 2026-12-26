package agent

import (
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FailureClass says how to go on after a session ended.
type FailureClass int

const (
	// FailureNetwork covers everything that may pass by itself.
	FailureNetwork FailureClass = iota
	// FailureTooLarge means a message exceeded the receiver's size limit. Other
	// uses of the same status code, such as an overloaded server, are not this.
	FailureTooLarge
	// FailureRejected means the server refused the token or the enrollment.
	FailureRejected
	// FailureDuplicate means another agent with the same ID took over.
	FailureDuplicate
	// FailureCertificate means the server could not prove its identity.
	FailureCertificate
)

// NeedsOperator reports whether trying again soon is pointless.
func (c FailureClass) NeedsOperator() bool {
	return c == FailureRejected || c == FailureDuplicate || c == FailureCertificate
}

// Texts of servers that predate status codes. A failed read of the token store
// arrives in the same wrapper as a rejection, so its texts are checked first.
var (
	legacyStoreFailures = []string{
		"store unavailable",
		"lookup failed",
		"valkey GET for key",
		"failed to convert valkey reply",
		"failed to generate agent token",
		"failed to store agent token",
		"failed to enroll agent",
	}
	legacyRejections = []string{
		"agent token validation failed",
		"agent token authentication failed",
		"must present auth_token",
		"enrollment credential rejected",
	}
)

func classifyStreamError(err error) FailureClass {
	st, ok := status.FromError(err)
	if !ok {
		return FailureNetwork
	}
	switch st.Code() {
	case codes.Unauthenticated, codes.PermissionDenied:
		return FailureRejected
	case codes.Aborted:
		return FailureDuplicate
	case codes.ResourceExhausted:
		if _, ok := refusedMessageSize(err); ok {
			return FailureTooLarge
		}
	case codes.Unknown:
		if !containsAny(st.Message(), legacyStoreFailures) && containsAny(st.Message(), legacyRejections) {
			return FailureRejected
		}
	}
	return FailureNetwork
}

// gRPC reports the size of the refused message and the limit only as text.
var messageTooLarge = regexp.MustCompile(`received message larger than max \((\d+) vs\. \d+\)`)

// refusedMessageSize returns the size of the message that exceeded the
// receiver's limit, if that is why the stream ended.
func refusedMessageSize(err error) (int, bool) {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.ResourceExhausted {
		return 0, false
	}
	match := messageTooLarge.FindStringSubmatch(st.Message())
	if match == nil {
		return 0, false
	}
	size, err := strconv.Atoi(match[1])
	return size, err == nil
}

func containsAny(text string, parts []string) bool {
	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

func (c FailureClass) String() string {
	switch c {
	case FailureRejected:
		return "rejected by the server"
	case FailureDuplicate:
		return "replaced by another agent with the same ID"
	case FailureCertificate:
		return "unable to verify the server"
	default:
		return "disconnected"
	}
}

// Advice tells the operator what to do about a failure that needs one.
func (a *Agent) Advice(class FailureClass) string {
	const seeDocs = " See documentation/agent-reconnect.md."
	switch class {
	case FailureCertificate:
		return "Cannot verify the identity of the Sirius server, so nothing was sent to it. Check SERVER_ADDRESS, GRPC_TLS_CA_FILE, GRPC_TLS_SERVER_NAME and the server certificate." + seeDocs
	case FailureDuplicate:
		return "Another agent connected with the agent ID " + a.config.AgentID + ". Stop one of them or give it its own AGENT_ID." + seeDocs
	case FailureRejected:
		return a.token.rejectedAdvice() + seeDocs
	default:
		return ""
	}
}
