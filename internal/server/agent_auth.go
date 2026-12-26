package server

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"

	"github.com/SiriusScan/app-agent/enrollment"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
)

// Agents that predate status codes look for this text.
const authFailedText = "agent token authentication failed"

func authError(code codes.Code, reason string, cause error) error {
	return &streamError{code: code, reason: authFailedText + ": " + reason, cause: cause}
}

func authStoreUnavailable(cause error) error {
	return authError(codes.Unavailable, "the server cannot use its token store right now, try again later", cause)
}

// readRecorder tells a failed read apart from a rejected token, which
// goapistore.ValidateAgentToken reports the same way.
type readRecorder struct {
	goapistore.KVStore
	readErr error
}

func (r *readRecorder) GetValue(ctx context.Context, key string) (goapistore.ValkeyResponse, error) {
	response, err := r.KVStore.GetValue(ctx, key)
	r.readErr = err
	return response, err
}

// validateAgentToken returns an Unavailable error when the token could not be checked.
func (s *Server) validateAgentToken(ctx context.Context, agentID, token string) (goapistore.AgentTokenMeta, error) {
	recorder := &readRecorder{KVStore: s.kvStore}
	var kv goapistore.KVStore = recorder
	// Keep compare-and-set visible: it refreshes the record's last-seen time.
	if cas, ok := s.kvStore.(goapistore.ValueCompareAndSetter); ok {
		kv = struct {
			*readRecorder
			goapistore.ValueCompareAndSetter
		}{recorder, cas}
	}
	meta, err := goapistore.ValidateAgentToken(ctx, kv, agentID, token)
	if err == nil {
		return meta, nil
	}
	if recorder.readErr != nil && !errors.Is(recorder.readErr, goapistore.ErrKeyNotFound) {
		return meta, authStoreUnavailable(err)
	}
	return meta, authError(codes.Unauthenticated, "the server does not accept this agent's token", err)
}

// authenticateUntilStop does not wait for a token check when the server stops: the
// store may be unreachable. An enrollment gets the time Stop gives to open streams,
// because a token that was stored and never sent would lock the agent out.
func (s *Server) authenticateUntilStop(ctx context.Context, agentID, suppliedToken, credential string) (string, error) {
	if suppliedToken == "" {
		return s.authenticateAgent(ctx, agentID, suppliedToken, credential)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	checked := make(chan error, 1)
	go func() {
		_, err := s.authenticateAgent(ctx, agentID, suppliedToken, credential)
		checked <- err
	}()
	select {
	case err := <-checked:
		return "", err
	case <-s.stopping():
		return "", &streamError{code: codes.Unavailable, reason: "the server is stopping"}
	}
}

// authenticateAgent returns a token only to the connection that atomically
// enrolled the agent. Failed reads, unsupported stores, and concurrent losers
// cannot enroll, replace a token, or register a stream.
func (s *Server) authenticateAgent(ctx context.Context, agentID, suppliedToken, credential string) (string, error) {
	if s.kvStore == nil {
		return "", authStoreUnavailable(errors.New("agent authentication store unavailable"))
	}
	if suppliedToken != "" {
		meta, err := s.validateAgentToken(ctx, agentID, suppliedToken)
		if err != nil {
			return "", err
		}
		if meta.CredentialID != "" {
			if err := s.authorizer().ValidateCredential(ctx, meta.CredentialID); err != nil {
				return "", authError(codes.PermissionDenied, "enrollment credential invalid or revoked", nil)
			}
		}
		return "", nil
	}

	alreadyEnrolled := authError(codes.Unauthenticated,
		fmt.Sprintf("agent %s is already enrolled and must present auth_token", agentID), nil)
	exists, err := goapistore.AgentTokenExists(ctx, s.kvStore, agentID)
	if err != nil {
		return "", authStoreUnavailable(err)
	}
	if exists {
		return "", alreadyEnrolled
	}
	identity, err := s.authorizer().AuthorizeEnrollment(ctx, enrollment.Request{AgentID: agentID, Credential: credential})
	if err != nil {
		return "", authError(codes.PermissionDenied, "enrollment credential rejected", nil)
	}
	generate := s.agentTokenGenerator
	if generate == nil {
		generate = goapistore.GenerateAgentToken
	}
	token, err := generate()
	if err != nil {
		return "", authError(codes.Unavailable, "the server could not create a token, try again later", err)
	}
	created, err := goapistore.StoreAgentTokenWithMetadataIfAbsent(ctx, s.kvStore, goapistore.AgentTokenMeta{AgentID: agentID, Token: token, SubjectID: identity.SubjectID, CredentialID: identity.CredentialID})
	if err != nil {
		return "", authStoreUnavailable(fmt.Errorf("failed to enroll agent: %w", err))
	}
	if !created {
		return "", alreadyEnrolled
	}
	return token, nil
}
