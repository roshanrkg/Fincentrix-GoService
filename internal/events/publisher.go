package events

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	EventLoanDisbursed = "loan.disbursed"
	EventEMIPaid       = "emi.paid"
	EventEMIOverdue    = "emi.overdue"
	EventLoanClosed    = "loan.closed"
)

type Publisher struct {
	client    *redis.Client
	streamKey string
}

func NewPublisher(addr, streamKey string) *Publisher {
	client := redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
	})
	return &Publisher{
		client:    client,
		streamKey: streamKey,
	}
}

func (p *Publisher) Ping(ctx context.Context) error {
	return p.client.Ping(ctx).Err()
}

func (p *Publisher) Close() error {
	return p.client.Close()
}

// Publish emits a structured domain event to Redis Streams for downstream consumers
// (e.g., Notification & Audit Dispatcher). Non-fatal if Redis is temporarily down.
func (p *Publisher) Publish(ctx context.Context, eventType string, payload map[string]any) {
	if p == nil || p.client == nil {
		return
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[events] failed to marshal %s payload: %v", eventType, err)
		return
	}

	pubCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	id, err := p.client.XAdd(pubCtx, &redis.XAddArgs{
		Stream: p.streamKey,
		MaxLen: 10000,
		Approx: true,
		Values: map[string]any{
			"event_type": eventType,
			"source":     "fincentrix-ledger",
			"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
			"payload":    string(raw),
		},
	}).Result()
	if err != nil {
		log.Printf("[events] failed to XADD %s to %s: %v", eventType, p.streamKey, err)
		return
	}

	log.Printf("[events] published %s (stream=%s id=%s)", eventType, p.streamKey, id)
}
