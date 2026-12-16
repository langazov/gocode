package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/langazov/gocode-go/internal/db"
)

// StoredMessage is a projected session_message row.
type StoredMessage struct {
	ID          string
	SessionID   string
	Type        string
	Seq         int
	TimeCreated int64
	TimeUpdated int64
	// Data is nil only in the result of ListSince, for a row that has not
	// changed since the caller's cutoff.
	Data json.RawMessage
}

type MessageStore struct {
	db *db.DB
}

func NewMessageStore(database *db.DB) *MessageStore {
	return &MessageStore{db: database}
}

// Append projects a message at an explicit sequence, allocated by the caller
// from the durable event stream.
func (s *MessageStore) Append(ctx context.Context, sessionID string, seq int, messageID, messageType string, data any) error {
	now := time.Now().UnixMilli()
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO session_message (id, session_id, type, seq, data, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		messageID, sessionID, messageType, seq, string(encoded), now, now)
	return err
}

// NextSeq returns the next session_message sequence for a session.
func (s *MessageStore) NextSeq(ctx context.Context, sessionID string) (int, error) {
	var seq sql.NullInt64
	err := s.db.QueryRow(ctx,
		`SELECT MAX(seq) FROM session_message WHERE session_id = ?`, sessionID).Scan(&seq)
	if err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return int(seq.Int64) + 1, nil
}

// List returns projected messages in sequence order.
func (s *MessageStore) List(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	return s.query(ctx, `
		SELECT id, session_id, type, seq, data, time_created, time_updated
		FROM session_message WHERE session_id = ? ORDER BY seq ASC`, sessionID)
}

func (s *MessageStore) query(ctx context.Context, query string, args ...any) ([]StoredMessage, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []StoredMessage
	for rows.Next() {
		var message StoredMessage
		// Scanned as bytes: database/sql copies the column once into the
		// slice, where scanning a string and converting copied it twice —
		// and a row here can be a megabyte of tool output.
		var data []byte
		if err := rows.Scan(&message.ID, &message.SessionID, &message.Type, &message.Seq, &data, &message.TimeCreated, &message.TimeUpdated); err != nil {
			return nil, err
		}
		if data != nil {
			message.Data = json.RawMessage(data)
		}
		result = append(result, message)
	}
	return result, rows.Err()
}

// ListSince returns every message of the session in sequence order, with Data
// loaded only for rows updated at or after since (a time_updated value, in
// milliseconds). The rest come back with nil Data: enough for a caller that
// already holds them to know they still exist, in what order, unchanged.
//
// This is what lets an interface refresh a long timeline after each tool call
// without the server reading, and the wire carrying, megabytes of history
// that did not change. The comparison is inclusive so that two updates inside
// one millisecond are both seen.
func (s *MessageStore) ListSince(ctx context.Context, sessionID string, since int64) ([]StoredMessage, error) {
	return s.query(ctx, `
		SELECT id, session_id, type, seq,
		       CASE WHEN time_updated >= ?2 THEN data END,
		       time_created, time_updated
		FROM session_message WHERE session_id = ?1 ORDER BY seq ASC`, sessionID, since)
}

// ListForRunner returns the history the model should see: when a compaction
// message exists, only the latest compaction and the messages after it are
// returned; otherwise the full history. Messages are ordered by sequence.
//
// The cut is made in SQL. It used to load every row of the session and slice
// in Go, so compacting a long session never made this read any cheaper — and
// the runner makes it on every step.
func (s *MessageStore) ListForRunner(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	return s.query(ctx, `
		SELECT id, session_id, type, seq, data, time_created, time_updated
		FROM session_message
		WHERE session_id = ?1
		  AND seq >= COALESCE((
			SELECT MAX(seq) FROM session_message
			WHERE session_id = ?1 AND type = 'compaction'), 0)
		ORDER BY seq ASC`, sessionID)
}

// ListUnsettledAssistants returns the assistant messages that may hold a tool
// call still marked pending or running. The match is textual, so it can
// return a message that merely quotes those words; callers decode and check.
// What it saves is loading and decoding every message of the session to find
// the handful — usually none — that an interrupted turn left behind.
func (s *MessageStore) ListUnsettledAssistants(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	return s.query(ctx, `
		SELECT id, session_id, type, seq, data, time_created, time_updated
		FROM session_message
		WHERE session_id = ? AND type = 'assistant'
		  AND (instr(data, '"pending"') > 0 OR instr(data, '"running"') > 0)
		ORDER BY seq ASC`, sessionID)
}

// Get returns one projected message by ID.
func (s *MessageStore) Get(ctx context.Context, messageID string) (*StoredMessage, error) {
	row := s.db.QueryRow(ctx, `
		SELECT id, session_id, type, seq, data, time_created
		FROM session_message WHERE id = ?`, messageID)
	var message StoredMessage
	var data string
	if err := row.Scan(&message.ID, &message.SessionID, &message.Type, &message.Seq, &data, &message.TimeCreated); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	message.Data = json.RawMessage(data)
	return &message, nil
}

func DecodeAssistant(data json.RawMessage) (AssistantMessage, error) {
	var message AssistantMessage
	if err := json.Unmarshal(data, &message); err != nil {
		return AssistantMessage{}, fmt.Errorf("session: decode assistant message: %w", err)
	}
	return message, nil
}
