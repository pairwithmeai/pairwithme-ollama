package messaging

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"github.com/googleapis/gax-go/v2"
)

type fakePubSubClient struct {
	request  *pubsubpb.PublishRequest
	response *pubsubpb.PublishResponse
	err      error
	closed   bool
}

func (c *fakePubSubClient) Publish(_ context.Context, req *pubsubpb.PublishRequest, _ ...gax.CallOption) (*pubsubpb.PublishResponse, error) {
	c.request = req
	return c.response, c.err
}
func (c *fakePubSubClient) Close() error { c.closed = true; return nil }
func TestPubSubPublishConfirmationAndRouting(t *testing.T) {
	for _, topic := range []string{"pairwithme.events", "projects/project/topics/pairwithme.events"} {
		client := &fakePubSubClient{response: &pubsubpb.PublishResponse{MessageIds: []string{"confirmed-id"}}}
		p := &PubSub{project: "project", client: client}
		data, attrs := []byte(`{"specversion":"1.0"}`), map[string]string{"type": "test"}
		id, err := p.Publish(context.Background(), topic, data, attrs)
		if err != nil || id != "confirmed-id" {
			t.Fatalf("id=%q err=%v", id, err)
		}
		if client.request.Topic != "projects/project/topics/pairwithme.events" || len(client.request.Messages) != 1 || !reflect.DeepEqual(client.request.Messages[0].Data, data) || !reflect.DeepEqual(client.request.Messages[0].Attributes, attrs) {
			t.Fatalf("bad request: %v", client.request)
		}
		if err := p.Close(); err != nil || !client.closed {
			t.Fatal("client not closed")
		}
	}
}
func TestPubSubDoesNotReportUnconfirmedSuccess(t *testing.T) {
	sentinel := errors.New("unavailable")
	for _, client := range []*fakePubSubClient{
		{err: sentinel}, {}, {response: &pubsubpb.PublishResponse{}}, {response: &pubsubpb.PublishResponse{MessageIds: []string{""}}}, {response: &pubsubpb.PublishResponse{MessageIds: []string{"one", "two"}}},
	} {
		p := &PubSub{project: "project", client: client}
		id, err := p.Publish(context.Background(), "pairwithme.events", nil, nil)
		if err == nil || id != "" {
			t.Fatalf("unconfirmed success: %q %v", id, err)
		}
		if client.err != nil && !errors.Is(err, sentinel) {
			t.Fatal("broker error lost")
		}
	}
}
func TestInvalidPubSubRouting(t *testing.T) {
	for _, topic := range []string{"", "bad/topic", "projects/p/not-topics/topic", "projects/p/topics/"} {
		client := new(fakePubSubClient)
		p := &PubSub{project: "project", client: client}
		if _, err := p.Publish(context.Background(), topic, nil, nil); err == nil || client.request != nil {
			t.Fatalf("invalid topic sent: %q", topic)
		}
	}
	for _, project := range []string{"", "projects/p", "bad project"} {
		if ValidateProject(project) == nil {
			t.Fatalf("accepted %q", project)
		}
	}
}
