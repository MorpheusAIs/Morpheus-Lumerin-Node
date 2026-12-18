package storages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	badger "github.com/dgraph-io/badger/v4"
	"github.com/ethereum/go-ethereum/common"
)

// Default TTL values for stored data
const (
	ActivityTTL = 24 * time.Hour
	SessionTTL  = 30 * 24 * time.Hour // 30 days; sessions are also cleaned by expiry handler
)

type SessionStorage struct {
	db *Storage
}

func NewSessionStorage(storage *Storage) *SessionStorage {
	return &SessionStorage{
		db: storage,
	}
}

// GetUser retrieves a user by address. Returns (nil, nil) if not found.
// Returns a non-nil error only on actual storage or deserialization failures.
func (s *SessionStorage) GetUser(addr string) (*User, error) {
	addr = strings.ToLower(addr)
	key := fmt.Sprintf("user:%s", addr)
	userJson, err := s.db.Get([]byte(key))
	if err != nil {
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("error reading user %s: %w", addr, err)
	}

	user := &User{}
	if err := json.Unmarshal(userJson, user); err != nil {
		return nil, fmt.Errorf("error unmarshaling user %s: %w", addr, err)
	}

	return user, nil
}

// AddUserBound stores a user record only if its public key derives to its
// address. This is the write path for records learned from untrusted inbound
// peers (MORRPC session.request): the store itself enforces key<->wallet
// binding, so a later write for the same address can only come from the
// wallet owner, and an owner can replace a stale record on the next request.
func (s *SessionStorage) AddUserBound(user *User) error {
	derived, err := lib.PubKeyHexToAddr(user.PubKey)
	if err != nil {
		return fmt.Errorf("invalid user pubkey: %w", err)
	}
	if derived != common.HexToAddress(user.Addr) {
		return fmt.Errorf("user pubkey does not derive to address")
	}
	return s.AddUser(user)
}

// AddUser stores a user record without binding the key to the address.
// Use AddUserBound for records learned from inbound peers. This unbound path
// exists for consumer-side provider records, where a contract provider's
// record legitimately holds the owner's key under the contract address and
// the caller has already validated the key against the resolved signer.
func (s *SessionStorage) AddUser(user *User) error {
	addr := strings.ToLower(user.Addr)
	key := fmt.Sprintf("user:%s", addr)
	userJson, err := json.Marshal(user)
	if err != nil {
		return err
	}

	return s.db.Set([]byte(key), userJson)
}

// GetSession retrieves a session by ID. Returns (nil, nil) if not found.
// Returns a non-nil error only on actual storage or deserialization failures.
func (s *SessionStorage) GetSession(id string) (*Session, error) {
	sessionJson, err := s.db.Get(formatSessionKey(id))
	if err != nil {
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("error reading session %s: %w", id, err)
	}

	session := &Session{}
	if err := json.Unmarshal(sessionJson, session); err != nil {
		return nil, fmt.Errorf("error unmarshaling session %s: %w", id, err)
	}

	return session, nil
}

// AddSession atomically stores a session and its model-session index in a single transaction.
func (s *SessionStorage) AddSession(session *Session) error {
	return s.db.RunInTransaction(func(txn *badger.Txn) error {
		return setSession(txn, session)
	})
}

// RestoreSession stores a session read from the chain. The chain does not know
// how the session was opened nor how its last receipt check ended, so both are
// kept from the record that is already there.
func (s *SessionStorage) RestoreSession(session *Session) error {
	for {
		err := s.db.RunInTransaction(func(txn *badger.Txn) error {
			var existing Session
			item, err := txn.Get(formatSessionKey(session.Id))
			if err == nil {
				// An unreadable record is replaced.
				_ = item.Value(func(val []byte) error { return json.Unmarshal(val, &existing) })
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return fmt.Errorf("error reading session %s: %w", session.Id, err)
			}

			restored := *session
			restored.TeeMode = existing.TeeMode
			restored.ServedModel = existing.ServedModel
			restored.LastReplyID = existing.LastReplyID
			restored.LastReceipt = existing.LastReceipt
			return setSession(txn, &restored)
		})
		// On a conflict the record has just been written by another caller.
		if !errors.Is(err, badger.ErrConflict) {
			return err
		}
	}
}

func setSession(txn *badger.Txn, session *Session) error {
	sessionJson, err := json.Marshal(session)
	if err != nil {
		return err
	}

	sessionEntry := badger.NewEntry(formatSessionKey(session.Id), sessionJson).WithTTL(SessionTTL)
	if err := txn.SetEntry(sessionEntry); err != nil {
		return fmt.Errorf("error storing session %s: %w", session.Id, err)
	}

	indexEntry := badger.NewEntry(formatModelSessionKey(session.ModelID, session.Id), []byte{}).WithTTL(SessionTTL)
	if err := txn.SetEntry(indexEntry); err != nil {
		return fmt.Errorf("error storing model-session index for %s: %w", session.Id, err)
	}

	return nil
}

// RemoveSession atomically removes a session and its model-session index.
func (s *SessionStorage) RemoveSession(id string) error {
	ses, err := s.GetSession(id)
	if err != nil {
		return fmt.Errorf("error looking up session %s for removal: %w", id, err)
	}
	if ses == nil {
		return nil
	}

	sessionId := strings.ToLower(id)
	return s.db.RunInTransaction(func(txn *badger.Txn) error {
		sessionKey := fmt.Sprintf("session:%s", sessionId)
		if err := txn.Delete([]byte(sessionKey)); err != nil {
			return fmt.Errorf("error deleting session %s: %w", sessionId, err)
		}

		modelSessionKey := formatModelSessionKey(ses.ModelID, sessionId)
		if err := txn.Delete(modelSessionKey); err != nil {
			return fmt.Errorf("error deleting model-session index for %s: %w", sessionId, err)
		}

		return nil
	})
}

// GetSessions returns all sessions using a single transaction to fetch keys and values.
// Accepts an optional context for cancellation during large scans.
func (s *SessionStorage) GetSessions(ctxOpts ...context.Context) ([]Session, error) {
	prefix := formatSessionKey("")
	_, values, err := s.db.GetPrefixWithValues(prefix, ctxOpts...)
	if err != nil {
		return nil, fmt.Errorf("error reading sessions: %w", err)
	}

	sessions := make([]Session, 0, len(values))
	for _, val := range values {
		session := Session{}
		if err := json.Unmarshal(val, &session); err != nil {
			return nil, fmt.Errorf("error unmarshaling session: %w", err)
		}
		sessions = append(sessions, session)
	}

	return sessions, nil
}

func (s *SessionStorage) GetSessionsForModel(modelID string) ([]string, error) {
	keys, err := s.db.GetPrefix(formatModelSessionKey(modelID, ""))
	if err != nil {
		return []string{}, err
	}

	sessionIDs := make([]string, len(keys))
	for i, key := range keys {
		_, sessionID := parseModelSessionKey(key)
		sessionIDs[i] = sessionID
	}

	return sessionIDs, nil
}

// AddApproval notes the TEE mode of a session that a caller will open by hand with
// this provider approval. The note is read once, when that session is opened.
func (s *SessionStorage) AddApproval(approval []byte, teeMode string) error {
	return s.db.SetWithTTL(formatApprovalKey(approval), []byte(teeMode), SessionTTL)
}

// GetApproval returns the noted TEE mode, and empty for an approval without one.
func (s *SessionStorage) GetApproval(approval []byte) (teeMode string, err error) {
	mode, err := s.db.Get(formatApprovalKey(approval))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("error reading a provider approval: %w", err)
	}
	return string(mode), nil
}

func formatApprovalKey(approval []byte) []byte {
	return []byte(fmt.Sprintf("approval:%x", approval))
}

// AddRelayRecord notes that the provider once signed that it serves the model
// through a NEAR relay. The note has no expiry and is never removed.
func (s *SessionStorage) AddRelayRecord(providerAddr string, modelID string) error {
	return s.db.Set(formatRelayKey(providerAddr, modelID), []byte{})
}

func (s *SessionStorage) HasRelayRecord(providerAddr string, modelID string) (bool, error) {
	_, err := s.db.Get(formatRelayKey(providerAddr, modelID))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("error reading relay record of provider %s: %w", providerAddr, err)
	}
	return true, nil
}

func formatRelayKey(providerAddr string, modelID string) []byte {
	return []byte(fmt.Sprintf("relay:%s:%s", strings.ToLower(providerAddr), strings.ToLower(modelID)))
}

func formatActivityPrefix(modelID string) []byte {
	return []byte(fmt.Sprintf("activity:%s:", strings.ToLower(modelID)))
}

func formatActivityKey(modelID string, endTime int64, sessionID string) []byte {
	return []byte(fmt.Sprintf("activity:%s:%d:%s", strings.ToLower(modelID), endTime, strings.ToLower(sessionID)))
}

func parseActivityKeyTimestamp(key []byte) (int64, error) {
	parts := strings.Split(string(key), ":")
	if len(parts) < 4 {
		return 0, fmt.Errorf("invalid activity key format: %s", string(key))
	}
	return strconv.ParseInt(parts[2], 10, 64)
}

// AddActivity stores each activity as an individual key-value entry.
func (s *SessionStorage) AddActivity(modelID string, activity *PromptActivity) error {
	modelID = strings.ToLower(modelID)
	key := formatActivityKey(modelID, activity.EndTime, activity.SessionID)
	activityJSON, err := json.Marshal(activity)
	if err != nil {
		return err
	}
	return s.db.SetWithTTL(key, activityJSON, ActivityTTL)
}

func (s *SessionStorage) GetActivities(modelID string) ([]*PromptActivity, error) {
	modelID = strings.ToLower(modelID)
	_, values, err := s.db.GetPrefixWithValues(formatActivityPrefix(modelID))
	if err != nil {
		return nil, fmt.Errorf("error reading activities for model %s: %w", modelID, err)
	}

	activities := make([]*PromptActivity, 0, len(values))
	for _, activityJSON := range values {
		var activity PromptActivity
		if err := json.Unmarshal(activityJSON, &activity); err != nil {
			return nil, fmt.Errorf("error unmarshaling activity for model %s: %w", modelID, err)
		}
		activities = append(activities, &activity)
	}

	return activities, nil
}

// RemoveOldActivities removes individual activity keys older than beforeTime.
func (s *SessionStorage) RemoveOldActivities(modelID string, beforeTime int64) error {
	modelID = strings.ToLower(modelID)
	keys, err := s.db.GetPrefix(formatActivityPrefix(modelID))
	if err != nil {
		return fmt.Errorf("error reading activity keys for model %s: %w", modelID, err)
	}

	return s.db.RunInTransaction(func(txn *badger.Txn) error {
		for _, key := range keys {
			endTime, err := parseActivityKeyTimestamp(key)
			if err != nil {
				continue
			}
			if endTime <= beforeTime {
				if err := txn.Delete(key); err != nil {
					return fmt.Errorf("error deleting activity key %s: %w", string(key), err)
				}
			}
		}
		return nil
	})
}

func formatModelSessionKey(modelID string, sessionID string) []byte {
	return []byte(fmt.Sprintf("model:%s:session:%s", strings.ToLower(modelID), strings.ToLower(sessionID)))
}

func formatSessionKey(sessionID string) []byte {
	return []byte(fmt.Sprintf("session:%s", strings.ToLower(sessionID)))
}

func parseModelSessionKey(key []byte) (string, string) {
	parts := strings.Split(string(key), ":")
	return parts[1], parts[3]
}

func parseSessionKey(key []byte) (string, string) {
	parts := strings.Split(string(key), ":")
	return parts[0], parts[1]
}
