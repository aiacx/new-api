package wsmanager

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
)

// Upgrade all publishers to DUAL before switching any subscriber to REPLAY.
// Both modes retain the previous per-DB topic for rolling upgrades and rollback.
func eventMode() string {
	switch strings.ToUpper(strings.TrimSpace(os.Getenv("PANSTAR_REDIS_EVENTS_MODE"))) {
	case "DUAL":
		return "DUAL"
	case "REPLAY":
		return "REPLAY"
	default:
		return "LEGACY"
	}
}

var appendClose = redis.NewScript(`
local x=redis.call('XREVRANGE',KEYS[1],'+','-','COUNT',1)
local prev=x[1] and x[1][1] or '0-0'
local id=redis.call('XADD',KEYS[1],'MAXLEN',1024,'*','p',prev,'b',ARGV[2])
redis.call('EXPIRE',KEYS[1],60)
redis.call('PUBLISH',ARGV[1],ARGV[2])
return id
`)

// Independent, in-process cursors: every node owns different sockets. No
// previous sockets survive a process restart. Never reset to "$" on reconnect.
type closeReader struct {
	client            *redis.Client
	key, last, origin string
	gaps              uint64
}

func newCloseReader(ctx context.Context, client *redis.Client, origin string) *closeReader {
	r := &closeReader{client: client, key: channelCloseTopic(client.Options().DB) + ":v1", last: "0-0", origin: origin}
	rows, err := client.XRevRangeN(ctx, r.key, "+", "-", 1).Result()
	if err != nil {
		common.SysLog(common.LogText("websocket close journal unavailable at startup: %v", err))
	} else if len(rows) != 0 {
		r.last = rows[0].ID
	}
	return r
}

func (r *closeReader) poll(ctx context.Context) error {
	rows, err := r.client.XRead(ctx, &redis.XReadArgs{Streams: []string{r.key, r.last}, Count: 32, Block: -1}).Result()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return err
	}
	for _, stream := range rows {
		if stream.Stream != r.key {
			return fmt.Errorf("unexpected websocket close stream")
		}
		for _, msg := range stream.Messages {
			prev, _ := msg.Values["p"].(string)
			if prev != r.last && prev != "0-0" {
				r.gaps++
				common.SysLog(common.LogText("websocket close journal history gap after %s before %s", r.last, msg.ID))
			}
			payload, _ := msg.Values["b"].(string)
			var event closeEvent
			if err := common.Unmarshal([]byte(payload), &event); err != nil || event.SentAt <= 0 {
				common.SysLog(common.LogText("invalid websocket close journal entry %s", msg.ID))
			} else if event.Origin != r.origin {
				// A close buffered while disconnected must not close sockets that
				// were registered later after the channel was enabled again.
				closeBefore(event.ChannelIDs, event.Reason, event.SentAt)
			}
			r.last = msg.ID
		}
	}
	return nil
}

func (r *closeReader) loop(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	paused := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := r.poll(ctx)
			if err != nil && !paused && ctx.Err() == nil {
				common.SysLog(common.LogText("websocket close journal read failed: %v", err))
			}
			if err == nil && paused {
				common.SysLog(common.LogText("websocket close journal resumed"))
			}
			paused = err != nil
		}
	}
}
