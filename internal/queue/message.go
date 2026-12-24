// Package queue defines the broker-independent consumer boundary.
package queue

import "context"

type Message struct {
	ID              string
	DeliveryAttempt int // 0 when the subscription does not report attempts
	Data            []byte
	Attributes      map[string]string
	Ack             func()
	Nack            func()
}
type Receiver interface {
	Receive(context.Context, func(context.Context, Message)) error
	Close() error
}
