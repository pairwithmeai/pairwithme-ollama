package messaging

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	pubsub "cloud.google.com/go/pubsub/v2"
	"github.com/jbrisbin/pairwithme/internal/queue"
	"google.golang.org/api/option"
)

type SubscriberConfig struct {
	Subscription           string        `required:"true" usage:"Existing consumer subscription ID or full resource name"`
	MaxOutstandingMessages int           `default:"1" usage:"Maximum concurrently processed command messages (concurrent sandbox runs)"`
	MaxOutstandingBytes    int           `default:"16777216" usage:"Maximum outstanding command bytes"`
	MaxExtension           time.Duration `default:"3h" usage:"How long the client keeps extending a message's ack deadline while a run is in progress"`
}

func (c SubscriberConfig) Validate() error {
	if c.MaxOutstandingMessages <= 0 || c.MaxOutstandingBytes <= 0 || c.MaxExtension <= 0 {
		return fmt.Errorf("Pub/Sub flow-control limits must be positive")
	}
	if c.Subscription == "" || strings.IndexFunc(c.Subscription, unicode.IsSpace) >= 0 {
		return fmt.Errorf("--pubsub.subscription is required and must not contain whitespace")
	}
	parts := strings.Split(c.Subscription, "/")
	if len(parts) == 1 {
		return nil
	}
	if len(parts) != 4 || parts[0] != "projects" || parts[1] == "" || parts[2] != "subscriptions" || parts[3] == "" {
		return fmt.Errorf("--pubsub.subscription must be a subscription ID or projects/PROJECT/subscriptions/SUBSCRIPTION")
	}
	return nil
}

type subscriptionReceiver interface {
	Receive(context.Context, func(context.Context, *pubsub.Message)) error
}
type Subscriber struct {
	client       *pubsub.Client
	subscription subscriptionReceiver
}

func OpenSubscriber(ctx context.Context, project, credentials string, cfg SubscriberConfig) (queue.Receiver, error) {
	if err := ValidateProject(project); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	var opts []option.ClientOption
	if credentials != "" {
		opts = append(opts, option.WithCredentialsFile(credentials))
	}
	client, err := pubsub.NewClient(ctx, project, opts...)
	if err != nil {
		return nil, fmt.Errorf("open Pub/Sub subscriber: %w", err)
	}
	return newSubscriber(client, cfg), nil
}
func newSubscriber(client *pubsub.Client, cfg SubscriberConfig) *Subscriber {
	subscriber := client.Subscriber(cfg.Subscription)
	subscriber.ReceiveSettings.MaxOutstandingMessages = cfg.MaxOutstandingMessages
	subscriber.ReceiveSettings.MaxOutstandingBytes = cfg.MaxOutstandingBytes
	subscriber.ReceiveSettings.MaxExtension = cfg.MaxExtension
	return &Subscriber{client: client, subscription: subscriber}
}
func (s *Subscriber) Close() error { return s.client.Close() }
func (s *Subscriber) Receive(ctx context.Context, handle func(context.Context, queue.Message)) error {
	return s.subscription.Receive(ctx, func(ctx context.Context, message *pubsub.Message) {
		attempt := 0
		if message.DeliveryAttempt != nil {
			attempt = *message.DeliveryAttempt
		}
		handle(ctx, queue.Message{ID: message.ID, DeliveryAttempt: attempt, Data: message.Data, Attributes: message.Attributes, Ack: message.Ack, Nack: message.Nack})
	})
}
