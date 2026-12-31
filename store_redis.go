package einoai

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type redisStore struct {
	rdb *redis.Client
	ttl time.Duration
}

type storedEvent struct {
	Type      EventType       `json:"type"`
	Data      json.RawMessage `json:"data,omitempty"`
	CreatedAt int64           `json:"createdAt"`
}

func newRedisStore(rdb *redis.Client, ttl time.Duration) *redisStore {
	return &redisStore{rdb: rdb, ttl: ttl}
}

func runKeyPrefix(sessionID string) string {
	return "agui:sessions:" + sessionID + ":runs:"
}

func runEventsKey(sessionID, runID string) string {
	return runKeyPrefix(sessionID) + runID + ":events"
}

func runMetaKey(sessionID, runID string) string {
	return runKeyPrefix(sessionID) + runID + ":meta"
}

func currentRunKey(sessionID string) string {
	return fmt.Sprintf("agui:sessions:%s:current_run", sessionID)
}

// The active pointer is also the session lock. Keep the most recently
// finished run separately so reading it never prevents the next turn.
func latestRunKey(sessionID string) string {
	return fmt.Sprintf("agui:sessions:%s:latest_run", sessionID)
}

func sessionKeysPattern(sessionID string) string {
	return fmt.Sprintf("agui:sessions:%s:*", escapeRedisGlob(sessionID))
}

func escapeRedisGlob(value string) string {
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`*`, `\*`,
		`?`, `\?`,
		`[`, `\[`,
		`]`, `\]`,
	)
	return replacer.Replace(value)
}

func (s *redisStore) ttlMilliseconds() int64 {
	if s.ttl <= 0 {
		return 0
	}
	ms := s.ttl.Milliseconds()
	if ms == 0 {
		return 1
	}
	return ms
}

func (s *redisStore) initRun(ctx context.Context, run *RunInfo) error {
	now := time.Now()
	run.CreatedAt = now
	run.UpdatedAt = now

	metadata, err := json.Marshal(run.Metadata)
	if err != nil {
		return fmt.Errorf("marshal metadata: %w", err)
	}

	const script = `
if redis.call("EXISTS", KEYS[1]) ~= 0 then
	return 0
end
-- A late retry of the first exchange must not restart a just-completed task.
local previous=redis.call("GET",KEYS[3])
if previous and ARGV[8]~="" and redis.call("HEXISTS",ARGV[9]..previous..":meta","used:"..ARGV[8])==1 then return 0 end
redis.call("HSET", KEYS[2],
	"session_id", ARGV[1],
	"run_id", ARGV[2],
	"status", ARGV[3],
	"error", ARGV[4],
	"created_at", ARGV[5],
	"updated_at", ARGV[5],
	"metadata", ARGV[6], "exchange_id",ARGV[8], "used:"..ARGV[8],"1")
redis.call("SET", KEYS[1], ARGV[2])
local ttl = tonumber(ARGV[7])
if ttl and ttl > 0 then
	redis.call("PEXPIRE", KEYS[1], ttl)
	redis.call("PEXPIRE", KEYS[2], ttl)
end
return 1
`
	created, err := s.rdb.Eval(ctx, script, []string{
		currentRunKey(run.SessionID),
		runMetaKey(run.SessionID, run.RunID),
		latestRunKey(run.SessionID),
	},
		run.SessionID,
		run.RunID,
		string(run.Status),
		run.Error,
		now.UnixMilli(),
		string(metadata),
		s.ttlMilliseconds(), run.ExchangeID, runKeyPrefix(run.SessionID),
	).Int()
	if err != nil {
		return err
	}
	if created == 0 {
		return ErrRunActive
	}
	return nil
}

func (s *redisStore) setRunStatus(ctx context.Context, sessionID, runID string, status RunStatus, errText string) error {
	const script = `
if redis.call("EXISTS", KEYS[1]) == 0 then
	return 0
end
local current = redis.call("HGET", KEYS[1], "status")
if current == "completed" or current == "cancelled" or current == "failed" then
	if current == ARGV[1] then
		return 1
	end
	return -1
end
redis.call("HSET", KEYS[1], "status", ARGV[1], "updated_at", ARGV[2], "error", ARGV[3])
local ttl = tonumber(ARGV[4])
if ttl and ttl > 0 then
	redis.call("PEXPIRE", KEYS[1], ttl)
	if redis.call("GET", KEYS[2]) == ARGV[5] then
		redis.call("PEXPIRE", KEYS[2], ttl)
	end
end
return 1
`
	updated, err := s.rdb.Eval(ctx, script, []string{
		runMetaKey(sessionID, runID),
		currentRunKey(sessionID),
	},
		string(status),
		time.Now().UnixMilli(),
		errText,
		s.ttlMilliseconds(),
		runID,
	).Int()
	if err != nil {
		return err
	}
	if updated == 0 {
		return ErrRunNotFound
	}
	if updated < 0 {
		return errRunTerminal
	}
	return nil
}

func (s *redisStore) clearCurrentRunIfMatches(ctx context.Context, sessionID, runID string) error {
	const script = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`
	return s.rdb.Eval(ctx, script, []string{currentRunKey(sessionID)}, runID).Err()
}

func (s *redisStore) getRun(ctx context.Context, sessionID, runID string) (*RunInfo, error) {
	// Run IDs are a single Redis key segment. Session IDs may contain
	// colons, so never allow an alternative split of a stored key.
	if strings.Contains(runID, ":") {
		return nil, nil
	}
	// Checkpoints and continuation snapshots stay private and may be large.
	fields := []string{"session_id", "run_id", "exchange_id", "status", "created_at", "updated_at", "error", "metadata", "interrupt"}
	raw, err := s.rdb.HMGet(ctx, runMetaKey(sessionID, runID), fields...).Result()
	values := make(map[string]string, len(raw))
	for i, v := range raw {
		values[fields[i]], _ = v.(string)
	}
	if err != nil {
		return nil, err
	}
	if values["session_id"] != sessionID || values["run_id"] != runID {
		return nil, nil
	}
	return runInfoFromHash(values), nil
}

func (s *redisStore) getCurrentRun(ctx context.Context, sessionID string) (*RunInfo, error) {
	runID, err := s.rdb.Get(ctx, currentRunKey(sessionID)).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	run, err := s.getRun(ctx, sessionID, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		_ = s.clearCurrentRunIfMatches(ctx, sessionID, runID)
	}
	return run, nil
}

func (s *redisStore) latestRun(ctx context.Context, sessionID string) (*RunInfo, error) {
	// MGET sees either side of the atomic handoff in finishRun, never a gap.
	ids, err := s.rdb.MGet(ctx, currentRunKey(sessionID), latestRunKey(sessionID)).Result()
	if err != nil {
		return nil, err
	}
	id, _ := ids[0].(string)
	if id == "" {
		id, _ = ids[1].(string)
	}
	if id == "" {
		return nil, nil
	}
	run, err := s.getRun(ctx, sessionID, id)
	if err != nil || run == nil || !isTerminalRunStatus(run.Status) {
		return run, err
	}
	// The stream may have been evicted separately from the metadata.
	n, err := s.rdb.XLen(ctx, runEventsKey(sessionID, id)).Result()
	if err != nil || n == 0 {
		return nil, err
	}
	return run, nil
}

func (s *redisStore) stopRun(ctx context.Context, sessionID, runID string) error {
	// Another worker may already have finished or started the next turn.
	const stop = `
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
redis.call("DEL", KEYS[1], KEYS[2], KEYS[3])
return 1`
	removed, err := s.rdb.Eval(ctx, stop, []string{
		currentRunKey(sessionID), runMetaKey(sessionID, runID), runEventsKey(sessionID, runID),
	}, runID).Int()
	if err != nil {
		return err
	}
	if removed == 0 {
		return ErrRunNotFound
	}
	return nil
}

func (s *redisStore) deleteRun(ctx context.Context, sessionID, runID string) error {
	if err := s.clearCurrentRunIfMatches(ctx, sessionID, runID); err != nil {
		return err
	}
	return s.rdb.Del(ctx, runMetaKey(sessionID, runID), runEventsKey(sessionID, runID)).Err()
}

func (s *redisStore) deleteSession(ctx context.Context, sessionID string) error {
	var cursor uint64
	for {
		keys, nextCursor, err := s.rdb.Scan(ctx, cursor, sessionKeysPattern(sessionID), 100).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			filtered := keys[:0]
			for _, key := range keys {
				if belongsToSessionKey(sessionID, key) {
					filtered = append(filtered, key)
				}
			}
			if len(filtered) > 0 {
				if err := s.rdb.Del(ctx, filtered...).Err(); err != nil {
					return err
				}
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			return nil
		}
	}
}

func belongsToSessionKey(sessionID, key string) bool {
	prefix := fmt.Sprintf("agui:sessions:%s:", sessionID)
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(key, prefix)
	if suffix == "current_run" || suffix == "latest_run" {
		return true
	}
	parts := strings.Split(suffix, ":")
	return len(parts) == 3 && parts[0] == "runs" && parts[1] != "" && (parts[2] == "meta" || parts[2] == "events")
}

func runInfoFromHash(values map[string]string) *RunInfo {
	createdAt, _ := strconv.ParseInt(values["created_at"], 10, 64)
	updatedAt, _ := strconv.ParseInt(values["updated_at"], 10, 64)

	var metadata map[string]any
	if values["metadata"] != "" {
		_ = json.Unmarshal([]byte(values["metadata"]), &metadata)
	}

	var pause *Interrupt
	if raw := values["interrupt"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &pause)
	}
	return &RunInfo{
		Interrupt: pause, ExchangeID: values["exchange_id"],
		SessionID: values["session_id"],
		RunID:     values["run_id"],
		Status:    RunStatus(values["status"]),
		CreatedAt: time.UnixMilli(createdAt),
		UpdatedAt: time.UnixMilli(updatedAt),
		Error:     values["error"],
		Metadata:  metadata,
	}
}

func (s *redisStore) appendEvent(ctx context.Context, ev RunEvent) (*RunEvent, error) {
	return s.appendForExchange(ctx, ev, "")
}

// A late background event must not cross a finish, interrupt or resume.
// Check the exchange and append atomically in the same stream as agent events.
func (s *redisStore) appendForExchange(ctx context.Context, ev RunEvent, exchange string) (*RunEvent, error) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now()
	}

	data, err := json.Marshal(ev.Data)
	if err != nil {
		return nil, fmt.Errorf("marshal event data: %w", err)
	}
	body, err := json.Marshal(storedEvent{
		Type:      ev.Type,
		Data:      data,
		CreatedAt: ev.CreatedAt.UnixMilli(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal event: %w", err)
	}

	ttl := s.ttlMilliseconds()
	var pauseID, pauseJSON string
	var saved []byte
	if pause, ok := ev.Data.(Interrupt); ok && ev.Type == EventInterrupted {
		pauseID, pauseJSON = pause.ID, string(data)
		saved = pause.snapshot
		ttl = pause.ttl
	}
	const script = `
if redis.call("EXISTS", KEYS[1]) == 0 then
	return "__missing__"
end
local status = redis.call("HGET", KEYS[1], "status")
if status == "completed" or status == "cancelled" or status == "failed" then
	return "__terminal__"
end
if ARGV[8] ~= "" and (status ~= "running" or redis.call("HGET", KEYS[1], "exchange_id") ~= ARGV[8] or redis.call("GET", KEYS[3]) ~= ARGV[4]) then
 return "__terminal__"
end
if ARGV[5] ~= "" and (status ~= "running" or redis.call("HEXISTS",KEYS[1],"cp:"..ARGV[4]) == 0 or redis.call("GET",KEYS[3])~=ARGV[4]) then return "__invalid_pause__" end
local id = redis.call("XADD", KEYS[2], "*", "data", ARGV[1], "ts", ARGV[2])
if ARGV[5] ~= "" then
 redis.call("HSET",KEYS[1],"status","interrupted","pause_id",ARGV[5],"snapshot",ARGV[7],"interrupt",ARGV[6],"updated_at",ARGV[2])
end
local ttl = tonumber(ARGV[3])
if ttl <= 0 and ARGV[5] ~= "" then
 for i=1,3 do redis.call("PERSIST",KEYS[i]) end
elseif ttl > 0 then
	redis.call("PEXPIRE", KEYS[1], ttl)
	redis.call("PEXPIRE", KEYS[2], ttl)
	if redis.call("GET", KEYS[3]) == ARGV[4] then
		redis.call("PEXPIRE", KEYS[3], ttl)
	end
end
return id
`
	result, err := s.rdb.Eval(ctx, script, []string{
		runMetaKey(ev.SessionID, ev.RunID),
		runEventsKey(ev.SessionID, ev.RunID),
		currentRunKey(ev.SessionID),
	}, string(body), ev.CreatedAt.UnixMilli(), ttl, ev.RunID, pauseID, pauseJSON, saved, exchange).Result()
	if err != nil {
		return nil, err
	}
	id, ok := result.(string)
	if !ok {
		return nil, fmt.Errorf("append event returned unexpected result %T", result)
	}
	switch id {
	case "__invalid_pause__":
		return nil, ErrCheckpoint
	case "__missing__":
		return nil, ErrRunNotFound
	case "__terminal__":
		return nil, errRunTerminal
	}

	ev.ID = id
	return &ev, nil
}

func (s *redisStore) finishRun(ctx context.Context, ev RunEvent, status RunStatus, errText string) (*RunEvent, error) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now()
	}
	data, err := json.Marshal(ev.Data)
	if err != nil {
		// A provider can attach non-JSON extras to partial output. If even
		// failure/cancellation cannot encode it, still release the session.
		finish, ok := ev.Data.(FinishData)
		if !ok || status == RunStatusCompleted {
			return nil, fmt.Errorf("marshal terminal event data: %w", err)
		}
		finish.Output = nil
		ev.Data = finish
		data, err = json.Marshal(finish)
		if err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(storedEvent{
		Type:      ev.Type,
		Data:      data,
		CreatedAt: ev.CreatedAt.UnixMilli(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal terminal event: %w", err)
	}

	// Publish error and finish in the same script. A competing cancellation
	// must not leave an error frame followed by a cancelled terminal event.
	var errorBody []byte
	if status == RunStatusFailed {
		payload, _ := json.Marshal(ErrorData{Message: errText})
		errorBody, err = json.Marshal(storedEvent{Type: EventError, Data: payload, CreatedAt: ev.CreatedAt.UnixMilli()})
		if err != nil {
			return nil, err
		}
	}
	const script = `
if redis.call("EXISTS", KEYS[1]) == 0 then
	return "__missing__"
end
local current_status = redis.call("HGET", KEYS[1], "status")
if current_status == "completed" or current_status == "cancelled" or current_status == "failed" then
	return "__terminal__"
end
if ARGV[7] ~= "" then
	redis.call("XADD", KEYS[2], "*", "data", ARGV[7], "ts", ARGV[2])
end
local id = redis.call("XADD", KEYS[2], "*", "data", ARGV[1], "ts", ARGV[2])
redis.call("HSET", KEYS[1], "status", ARGV[3], "updated_at", ARGV[2], "error", ARGV[4])
redis.call("HDEL",KEYS[1],"interrupt","pause_id","snapshot")
for _,field in ipairs(redis.call("HKEYS",KEYS[1])) do
 if string.sub(field,1,3)=="cp:" then redis.call("HDEL",KEYS[1],field) end
end
local ttl = tonumber(ARGV[6])
if redis.call("GET", KEYS[3]) == ARGV[5] then
 redis.call("SET", KEYS[4], ARGV[5])
 if ttl > 0 then redis.call("PEXPIRE", KEYS[4], ttl) end
 redis.call("DEL", KEYS[3])
end
if ttl and ttl > 0 then
	redis.call("PEXPIRE", KEYS[1], ttl)
	redis.call("PEXPIRE", KEYS[2], ttl)
end
return id
`
	result, err := s.rdb.Eval(ctx, script, []string{
		runMetaKey(ev.SessionID, ev.RunID),
		runEventsKey(ev.SessionID, ev.RunID),
		currentRunKey(ev.SessionID), latestRunKey(ev.SessionID),
	}, string(body), ev.CreatedAt.UnixMilli(), string(status), errText, ev.RunID, s.ttlMilliseconds(), string(errorBody)).Result()
	if err != nil {
		return nil, err
	}
	id, ok := result.(string)
	if !ok {
		return nil, fmt.Errorf("finish run returned unexpected result %T", result)
	}
	switch id {
	case "__missing__":
		return nil, ErrRunNotFound
	case "__terminal__":
		return nil, errRunTerminal
	}
	ev.ID = id
	return &ev, nil
}

// heartbeat extends the three keys together while the original worker
// still owns the session. A quiet model can outlast the TTL.
// Never create missing keys or renew the retention period of terminal runs.
func (s *redisStore) heartbeat(ctx context.Context, sessionID, runID string) (*RunInfo, error) {
	const script = `
local status=redis.call("HGET",KEYS[1],"status")
if not status then return "" end
if status=="completed" or status=="failed" or status=="cancelled" or status=="interrupted" then return status end
if redis.call("GET",KEYS[3])~=ARGV[1] then return "" end
local ttl=tonumber(ARGV[2])
if ttl>0 then
	for i=1,3 do
		if redis.call("PTTL",KEYS[i])<ttl/2 then redis.call("PEXPIRE",KEYS[i],ttl) end
	end
end
return status`
	status, err := s.rdb.Eval(ctx, script, []string{runMetaKey(sessionID, runID), runEventsKey(sessionID, runID), currentRunKey(sessionID)}, runID, s.ttlMilliseconds()).Text()
	if err != nil || status == "" {
		return nil, err
	}
	return &RunInfo{Status: RunStatus(status)}, nil
}

func (s *redisStore) readAfter(ctx context.Context, sessionID, runID, lastID string, block time.Duration, count int64) ([]*RunEvent, error) {
	if lastID == "" {
		lastID = "0-0"
	}
	streams, err := s.rdb.XRead(ctx, &redis.XReadArgs{
		Streams: []string{runEventsKey(sessionID, runID), lastID},
		Count:   count,
		Block:   block,
	}).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var out []*RunEvent
	for _, stream := range streams {
		for _, msg := range stream.Messages {
			data, _ := msg.Values["data"].(string)
			ev, err := decodeStoredEvent(sessionID, runID, msg.ID, data)
			if err != nil {
				return nil, err
			}
			out = append(out, ev)
		}
	}
	return out, nil
}

func decodeStoredEvent(sessionID, runID, id, data string) (*RunEvent, error) {
	var stored storedEvent
	if err := json.Unmarshal([]byte(data), &stored); err != nil {
		return nil, err
	}
	var payload any
	if len(stored.Data) > 0 && string(stored.Data) != "null" {
		var m map[string]any
		if err := json.Unmarshal(stored.Data, &m); err != nil {
			return nil, err
		}
		payload = m
	}
	return &RunEvent{
		ID:        id,
		SessionID: sessionID,
		RunID:     runID,
		Type:      stored.Type,
		Data:      payload,
		CreatedAt: time.UnixMilli(stored.CreatedAt),
	}, nil
}
