package messaging

import (
	"context"
	"reflect"
	"testing"
	"time"

	pubsub "cloud.google.com/go/pubsub/v2/apiv1"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestPubSubClientWaitsForBrokerConfirmation(t *testing.T) {
	server := pstest.NewServerWithAddress("127.0.0.1:0")
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := pubsub.NewTopicAdminClient(ctx, option.WithEndpoint(server.Addr), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const topic = "projects/project/topics/pairwithme.events"
	if _, err := client.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	transport := &PubSub{project: "project", client: client}
	data, attrs := []byte(`{"specversion":"1.0"}`), map[string]string{"type": "ai.pairwithme.github.command.detected.v2"}
	id, err := transport.Publish(ctx, "pairwithme.events", data, attrs)
	if err != nil {
		t.Fatal(err)
	}
	stored := server.Message(id)
	if stored == nil || stored.Topic != topic || !reflect.DeepEqual(stored.Data, data) || !reflect.DeepEqual(stored.Attributes, attrs) {
		t.Fatalf("message not confirmed in broker: %+v", stored)
	}
}
