package bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	stateVersion          = 2
	unknownOutcomeMessage = "previous execution has an unknown outcome after the agent host restarted; reconcile it manually or use a new A2A message ID"
	maxInvocationRecords  = 256
	maxSessionRecords     = 256
)

type invocationStatus string

const (
	invocationRunning        invocationStatus = "running"
	invocationCompleted      invocationStatus = "completed"
	invocationFailed         invocationStatus = "failed"
	invocationCanceled       invocationStatus = "canceled"
	invocationUnknownOutcome invocationStatus = "unknown_outcome"
)

type invocationRecord struct {
	PromptDigest string           `json:"promptDigest"`
	Status       invocationStatus `json:"status"`
	Response     string           `json:"response,omitempty"`
	SessionID    string           `json:"sessionId,omitempty"`
	Error        string           `json:"error,omitempty"`
	SessionKey   string           `json:"sessionKey,omitempty"`
	UpdatedAt    int64            `json:"updatedAt,omitempty"`
}

type persistedState struct {
	Version     int                         `json:"version"`
	Sessions    map[string]string           `json:"sessions"`
	Invocations map[string]invocationRecord `json:"invocations"`
}

type sessionStore struct {
	mu    sync.Mutex
	path  string
	state persistedState
}

func loadSessionStore(path string) (*sessionStore, error) {
	store := &sessionStore{
		path: path,
		state: persistedState{
			Version:     stateVersion,
			Sessions:    map[string]string{},
			Invocations: map[string]invocationRecord{},
		},
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read agent host state: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("protect agent host state: %w", err)
	}

	state, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	store.state = state
	if len(store.state.Sessions) > maxSessionRecords || len(store.state.Invocations) > maxInvocationRecords {
		return nil, fmt.Errorf("agent host state exceeds the supported retention limits")
	}

	dirty := false
	for key, record := range store.state.Invocations {
		if record.Status != invocationRunning {
			continue
		}
		record.Status = invocationUnknownOutcome
		record.Error = unknownOutcomeMessage
		record.UpdatedAt = time.Now().UnixNano()
		store.state.Invocations[key] = record
		dirty = true
	}
	if dirty {
		if err := store.persistLocked(); err != nil {
			return nil, err
		}
	}
	return store, nil
}

func decodeState(data []byte) (persistedState, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return persistedState{}, fmt.Errorf("parse agent host state: %w", err)
	}

	if _, versioned := fields["version"]; versioned {
		var state persistedState
		if err := json.Unmarshal(data, &state); err != nil {
			return persistedState{}, fmt.Errorf("parse agent host state: %w", err)
		}
		if state.Version != stateVersion {
			return persistedState{}, fmt.Errorf("unsupported agent host state version %d", state.Version)
		}
		if state.Sessions == nil {
			state.Sessions = map[string]string{}
		}
		if state.Invocations == nil {
			state.Invocations = map[string]invocationRecord{}
		}
		return state, nil
	}

	// Migrate the original context-to-session flat map in memory. It is written
	// in the versioned format on the next state transition.
	var sessions map[string]string
	if err := json.Unmarshal(data, &sessions); err != nil {
		return persistedState{}, fmt.Errorf("parse legacy session state: %w", err)
	}
	if sessions == nil {
		sessions = map[string]string{}
	}
	return persistedState{
		Version:     stateVersion,
		Sessions:    sessions,
		Invocations: map[string]invocationRecord{},
	}, nil
}

// startInvocation durably reserves an incoming A2A message before a CLI is
// started. The returned boolean is false when the stored terminal result must
// be replayed instead. A digest mismatch is rejected without changing state.
func (s *sessionStore) startInvocation(invocationKey, promptDigest, sessionKey string) (invocationRecord, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	previousSessionID := s.state.Sessions[sessionKey]
	if record, ok := s.state.Invocations[invocationKey]; ok {
		if record.PromptDigest != promptDigest {
			return invocationRecord{}, previousSessionID, false, fmt.Errorf("A2A message ID conflicts with a different prompt")
		}
		return record, previousSessionID, false, nil
	}
	if _, exists := s.state.Sessions[sessionKey]; !exists && len(s.state.Sessions) >= maxSessionRecords {
		return invocationRecord{}, previousSessionID, false, fmt.Errorf("agent host session retention limit reached")
	}

	pruned := s.pruneTerminalInvocationsLocked(maxInvocationRecords - 1)
	if len(s.state.Invocations) >= maxInvocationRecords {
		return invocationRecord{}, previousSessionID, false, fmt.Errorf("agent host invocation retention limit reached")
	}
	record := invocationRecord{
		PromptDigest: promptDigest,
		Status:       invocationRunning,
		SessionKey:   sessionKey,
		UpdatedAt:    time.Now().UnixNano(),
	}
	s.state.Invocations[invocationKey] = record
	if err := s.persistLocked(); err != nil {
		delete(s.state.Invocations, invocationKey)
		for key, oldRecord := range pruned {
			s.state.Invocations[key] = oldRecord
		}
		return invocationRecord{}, previousSessionID, false, err
	}
	return record, previousSessionID, true, nil
}

func (s *sessionStore) finishInvocation(invocationKey, sessionKey string, status invocationStatus, response, sessionID, errorMessage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	previous, ok := s.state.Invocations[invocationKey]
	if !ok {
		return fmt.Errorf("finish unreserved invocation %q", invocationKey)
	}
	if len(response) > maxResponseBytes {
		return fmt.Errorf("agent response exceeds the persistence limit")
	}
	if status == invocationCompleted && sessionID != "" {
		if _, exists := s.state.Sessions[sessionKey]; !exists && len(s.state.Sessions) >= maxSessionRecords {
			return fmt.Errorf("agent host session retention limit reached")
		}
	}
	updated := previous
	updated.Status = status
	updated.Response = response
	updated.SessionID = sessionID
	updated.Error = errorMessage
	updated.SessionKey = sessionKey
	updated.UpdatedAt = time.Now().UnixNano()
	s.state.Invocations[invocationKey] = updated

	previousSessionID, hadPreviousSession := s.state.Sessions[sessionKey]
	if status == invocationCompleted && sessionID != "" {
		s.state.Sessions[sessionKey] = sessionID
	}
	if err := s.persistLocked(); err != nil {
		s.state.Invocations[invocationKey] = previous
		if status == invocationCompleted && sessionID != "" {
			if hadPreviousSession {
				s.state.Sessions[sessionKey] = previousSessionID
			} else {
				delete(s.state.Sessions, sessionKey)
			}
		}
		return err
	}
	return nil
}

func (s *sessionStore) pruneTerminalInvocationsLocked(target int) map[string]invocationRecord {
	pruned := map[string]invocationRecord{}
	if len(s.state.Invocations) <= target {
		return pruned
	}
	type candidate struct {
		key       string
		updatedAt int64
	}
	var candidates []candidate
	for key, record := range s.state.Invocations {
		if record.Status != invocationRunning {
			candidates = append(candidates, candidate{key: key, updatedAt: record.UpdatedAt})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].updatedAt == candidates[j].updatedAt {
			return candidates[i].key < candidates[j].key
		}
		return candidates[i].updatedAt < candidates[j].updatedAt
	})
	for _, item := range candidates {
		if len(s.state.Invocations) <= target {
			break
		}
		pruned[item.key] = s.state.Invocations[item.key]
		delete(s.state.Invocations, item.key)
	}
	return pruned
}

func (s *sessionStore) invocation(key string) (invocationRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.state.Invocations[key]
	return record, ok
}

func (s *sessionStore) persistLocked() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode agent host state: %w", err)
	}
	directory := filepath.Dir(s.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create agent host state directory: %w", err)
	}
	tmp, err := os.CreateTemp(directory, ".agent-host-state-*.json")
	if err != nil {
		return fmt.Errorf("create temporary agent host state: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("protect temporary agent host state: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary agent host state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary agent host state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary agent host state: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace agent host state: %w", err)
	}
	if err := os.Chmod(s.path, 0o600); err != nil {
		return fmt.Errorf("protect agent host state: %w", err)
	}
	return nil
}
