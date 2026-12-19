package envoy

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

const (
	envoySessionIDKey = "voice_envoy_session_id"
	envoyResumeKey    = "voice_envoy_resume"
)

// AppState stores the unit's Envoy session identity and resume point.
type AppState interface {
	GetAppState(key string) (string, bool, error)
	SetAppState(key, value string) error
}

// EnvoyState configures the unit's Envoy session from persistent state.
type EnvoyState struct {
	SessionID  string
	Resume     *ResumePoint
	SaveResume func(ResumePoint) error
}

// LoadEnvoyState loads the session identity and resume point, creating an
// identity when the stored value is absent or invalid.
func LoadEnvoyState(state AppState) (EnvoyState, error) {
	id, err := LoadSessionID(state)
	if err != nil {
		return EnvoyState{}, err
	}
	loaded := EnvoyState{
		SessionID: id,
		SaveResume: func(point ResumePoint) error {
			encoded, err := json.Marshal(point)
			if err != nil {
				return err
			}
			return state.SetAppState(envoyResumeKey, string(encoded))
		},
	}
	raw, ok, err := state.GetAppState(envoyResumeKey)
	if err != nil {
		return EnvoyState{}, err
	}
	if ok {
		var point ResumePoint
		if err := json.Unmarshal([]byte(raw), &point); err != nil {
			return EnvoyState{}, fmt.Errorf("read the Envoy resume point: %w", err)
		}
		if point.StreamID != "" {
			loaded.Resume = &point
		}
	}
	return loaded, nil
}

// AppStateInit is an AppState that stores a value under a key unless the key
// holds one, in one step, and answers the value the key then holds
// (storage.SQLiteStore.InitAppState).
type AppStateInit interface {
	InitAppState(key, value string) (string, error)
}

// LoadSessionID loads the unit's Envoy session id, creating one when the
// stored value is absent or invalid: the session the voice registers, and the
// one the unit's broker token acts as. The voice and the token's trade each
// load it, and two that both found none would each write an id of their own,
// so the voice could register under one while the token acts as the other:
// where state is an AppStateInit, the id is created in one step, and each
// gets the one stored.
func LoadSessionID(state AppState) (string, error) {
	id, ok, err := state.GetAppState(envoySessionIDKey)
	if err != nil {
		return "", err
	}
	if ok && ValidSessionID(id) == nil {
		return id, nil
	}
	fresh := uuid.NewString()
	if creator, can := state.(AppStateInit); can && !ok {
		stored, err := creator.InitAppState(envoySessionIDKey, fresh)
		if err != nil {
			return "", err
		}
		if ValidSessionID(stored) == nil {
			return stored, nil
		}
	}
	if err := state.SetAppState(envoySessionIDKey, fresh); err != nil {
		return "", err
	}
	return fresh, nil
}
