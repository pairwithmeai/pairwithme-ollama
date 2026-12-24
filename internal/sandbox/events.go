package sandbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
)

// Kubelet records stdout even during attach. Each worker supplies a fresh
// 256-bit key on private stdin. Only stdout uses this key. Never put it in
// Task, argv, environment, files or diagnostics.
type EventStream struct {
	aead     cipher.AEAD
	sequence uint64
}

func StartEvents(w io.Writer) (*EventStream, error) {
	var key [32]byte
	rand.Read(key[:])
	if _, err := w.Write(key[:]); err != nil {
		return nil, err
	}
	return eventStream(key)
}

func AcceptEvents(r io.Reader) (*EventStream, error) {
	var key [32]byte
	if _, err := io.ReadFull(r, key[:]); err != nil {
		return nil, err
	}
	return eventStream(key)
}

func eventStream(key [32]byte) (*EventStream, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &EventStream{aead: aead}, nil
}

// The authenticated sequence prevents replay or reordering within a run.
// Callers serialize all writes, including heartbeats.
const MaxEventLineBytes = 8 << 20

// EventFitsLine accounts for the encrypted envelope and its outer base64 JSON.
func (s *EventStream) EventFitsLine(event Event) bool {
	data, err := json.Marshal(event)
	return err == nil && base64.StdEncoding.EncodedLen(len(data)+s.aead.Overhead())+3 < MaxEventLineBytes
}

func (s *EventStream) WriteEvent(w io.Writer, event Event) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	sealed := s.aead.Seal(nil, nil, data, binary.BigEndian.AppendUint64(nil, s.sequence))
	s.sequence++
	return json.NewEncoder(w).Encode(sealed)
}

func (s *EventStream) OpenEvent(line []byte) (Event, error) {
	var sealed []byte
	var event Event
	invalid := errors.New("invalid encrypted sandbox event")
	if json.Unmarshal(line, &sealed) != nil || len(sealed) < s.aead.Overhead() {
		return event, invalid
	}
	data, err := s.aead.Open(nil, nil, sealed, binary.BigEndian.AppendUint64(nil, s.sequence))
	if err != nil || json.Unmarshal(data, &event) != nil {
		return Event{}, invalid
	}
	s.sequence++
	return event, nil
}
