// Package messaging contains broker adapters for structured CloudEvents.
package messaging

import (
	"context"
	"fmt"
	"strings"

	pubsub "cloud.google.com/go/pubsub/v2/apiv1"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/option"
)

type pubsubClient interface {
	Publish(context.Context, *pubsubpb.PublishRequest, ...gax.CallOption) (*pubsubpb.PublishResponse, error)
	Close() error
}
type PubSub struct {
	project string
	client  pubsubClient
}

// Publisher publishes one message to a topic and returns its message ID.
type Publisher interface {
	Publish(ctx context.Context, topic string, data []byte, attributes map[string]string) (string, error)
	Close() error
}

func OpenPubSub(ctx context.Context, project, credentials string) (Publisher, error) {
	if err := ValidateProject(project); err != nil {
		return nil, err
	}
	var opts []option.ClientOption
	if credentials != "" {
		opts = append(opts, option.WithCredentialsFile(credentials))
	}
	client, err := pubsub.NewTopicAdminClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("open Pub/Sub publisher: %w", err)
	}
	return &PubSub{project: project, client: client}, nil
}
func (p *PubSub) Close() error { return p.client.Close() }

// Publish uses a synchronous RPC: no success is reported merely for enqueueing
// a message in a local buffer. The caller's context bounds SDK RPC retries.
func (p *PubSub) Publish(ctx context.Context, topic string, data []byte, attributes map[string]string) (string, error) {
	if strings.TrimSpace(topic) == "" {
		return "", fmt.Errorf("Pub/Sub topic is empty")
	}
	name := topic
	if !strings.HasPrefix(topic, "projects/") {
		if strings.ContainsAny(topic, "/ \t\r\n") {
			return "", fmt.Errorf("invalid Pub/Sub topic")
		}
		name = "projects/" + p.project + "/topics/" + topic
	} else {
		parts := strings.Split(topic, "/")
		if len(parts) != 4 || parts[1] == "" || parts[2] != "topics" || parts[3] == "" {
			return "", fmt.Errorf("invalid Pub/Sub topic resource")
		}
	}
	response, err := p.client.Publish(ctx, &pubsubpb.PublishRequest{Topic: name, Messages: []*pubsubpb.PubsubMessage{{Data: data, Attributes: attributes}}})
	if err != nil {
		return "", err
	}
	if response == nil || len(response.MessageIds) != 1 || response.MessageIds[0] == "" {
		return "", fmt.Errorf("Pub/Sub did not return a message confirmation ID")
	}
	return response.MessageIds[0], nil
}

func ValidateProject(project string) error {
	if strings.TrimSpace(project) == "" || strings.ContainsAny(project, "/ \t\r\n") {
		return fmt.Errorf("--gcp.project must be a project ID")
	}
	return nil
}
