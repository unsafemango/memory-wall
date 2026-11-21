package live

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel is the Postgres notification channel the triggers send on.
const Channel = "memory_wall_changes"

// idleGrace is how long the listener keeps its connection after the last
// page closes, so someone moving between pages doesn't reconnect each time.
var idleGrace = time.Minute

// Listen passes database change notifications to the hub until ctx is
// cancelled. It only holds a connection while a page is open, so when nobody
// is watching Neon can let the database sleep. If the connection drops it
// reconnects.
//
// Each time it starts listening, every page is told to reload, since a change
// could have happened between a page loading and the listener connecting.
func Listen(ctx context.Context, db *pgxpool.Pool, hub *Hub, logger *slog.Logger) {
	for ctx.Err() == nil {
		if !hub.watched() {
			select {
			case <-ctx.Done():
				return
			case <-hub.activity:
				continue
			}
		}

		listenCtx, stop := context.WithCancel(ctx)
		go stopWhenUnwatched(listenCtx, stop, hub)
		err := listenOnce(listenCtx, db, hub, logger, func() { hub.publishAll("RESYNC") })
		idle := listenCtx.Err() != nil
		stop()

		if ctx.Err() != nil {
			return
		}
		if idle {
			logger.Info("change listener paused, no pages open")
			continue
		}
		logger.Error("change listener stopped, retrying", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// stopWhenUnwatched calls stop once no page has been subscribed for idleGrace.
func stopWhenUnwatched(ctx context.Context, stop context.CancelFunc, hub *Hub) {
	var grace <-chan time.Time
	var timer *time.Timer
	for {
		if hub.watched() {
			if timer != nil {
				timer.Stop()
				timer, grace = nil, nil
			}
		} else if timer == nil {
			timer = time.NewTimer(idleGrace)
			grace = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-hub.activity:
		case <-grace:
			if !hub.watched() {
				stop()
				return
			}
			timer, grace = nil, nil
		}
	}
}

func listenOnce(ctx context.Context, db *pgxpool.Pool, hub *Hub, logger *slog.Logger, onReady func()) error {
	conn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection is closed rather than handed back, so a pooled
	// connection is never left listening.
	defer func() {
		conn.Conn().Close(context.Background())
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	onReady()

	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var c Change
		if err := json.Unmarshal([]byte(n.Payload), &c); err != nil {
			logger.Warn("bad change notification", "payload", n.Payload, "error", err)
			continue
		}
		hub.Publish(c)
	}
}
