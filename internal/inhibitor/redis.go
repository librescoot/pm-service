package inhibitor

import (
	"context"
	"encoding/json"
	"log"

	redis_ipc "github.com/librescoot/redis-ipc"
)

const (
	redisInhibitHash    = "power:inhibits"
	redisInhibitChannel = "power:inhibits"
)

type redisInhibitData struct {
	ID       string `json:"id"`
	Who      string `json:"who"`
	What     string `json:"what"`
	Why      string `json:"why"`
	Type     string `json:"type"`
	Duration int64  `json:"duration"`
	Created  int64  `json:"created"`
}

// StartRedisListener mirrors the power:inhibits Redis hash before and after each notification.
func (m *Manager) StartRedisListener(ctx context.Context, client *redis_ipc.Client, logger *log.Logger) {
	m.syncRedisInhibitors(client, logger)

	sub, err := redis_ipc.Subscribe[string](client, redisInhibitChannel, func(_ string) error {
		m.syncRedisInhibitors(client, logger)
		return nil
	})
	if err != nil {
		logger.Printf("Failed to subscribe to %s: %v", redisInhibitChannel, err)
		return
	}
	defer sub.Unsubscribe()

	<-ctx.Done()
}

// syncRedisInhibitors makes Redis-owned manual inhibitors authoritative.
func (m *Manager) syncRedisInhibitors(client *redis_ipc.Client, logger *log.Logger) {
	entries, err := client.HGetAll(redisInhibitHash)
	if err != nil {
		logger.Printf("Failed to read %s: %v", redisInhibitHash, err)
		return
	}

	wantIDs := make(map[string]redisInhibitData)
	for id, raw := range entries {
		var data redisInhibitData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			logger.Printf("Failed to parse inhibitor %s: %v", id, err)
			continue
		}
		data.ID = id
		wantIDs[id] = data
	}

	changed := false

	m.mutex.Lock()

	remaining := make([]*Inhibitor, 0, len(m.manualInhibitors))
	for _, inh := range m.manualInhibitors {
		if inh.redisID == "" {
			remaining = append(remaining, inh)
			continue
		}
		data, ok := wantIDs[inh.redisID]
		if !ok {
			logger.Printf("Redis inhibitor removed: %s (%s)", inh.redisID, inh.Why)
			changed = true
			continue
		}
		delete(wantIDs, inh.redisID)
		// Owners rewrite their entry in place to change its reason or type.
		// Replace rather than mutate: callers read inhibitors outside the lock.
		if updated := redisInhibitor(inh.redisID, data); *updated != *inh {
			logger.Printf("Redis inhibitor updated: %s (%s) by %s: %s", inh.redisID, data.Type, data.Who, data.Why)
			inh = updated
			changed = true
		}
		remaining = append(remaining, inh)
	}
	m.manualInhibitors = remaining

	for id, data := range wantIDs {
		m.manualInhibitors = append(m.manualInhibitors, redisInhibitor(id, data))
		logger.Printf("Redis inhibitor added: %s (%s) by %s — %s", id, data.Type, data.Who, data.Why)
		changed = true
	}

	m.mutex.Unlock()

	if changed && m.onChange != nil {
		m.onChange()
	}
}

func redisInhibitor(id string, data redisInhibitData) *Inhibitor {
	inhibType := TypeBlock
	switch data.Type {
	case "delay":
		inhibType = TypeDelay
	case "suspend-only":
		inhibType = TypeSuspendOnly
	case "block-except-last-ditch":
		inhibType = TypeBlockExceptLastDitch
	}
	return &Inhibitor{
		Who:     data.Who,
		What:    data.What,
		Why:     data.Why,
		Type:    inhibType,
		redisID: id,
	}
}
