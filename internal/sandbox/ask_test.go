package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"

	"testing"
)

func TestAskProtocol(t *testing.T) {
	archive, err := emptyArchive()
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	if _, err := tar.NewReader(gz).Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("wanted empty archive, got %v", err)
	}
	var wire bytes.Buffer
	reader, err := StartEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := AcceptEvents(&wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []Event{{Type: EventHeartbeat}, {Type: EventResult, Result: &Result{Outcome: OutcomeDone, Summary: "private-answer"}}} {
		if err := writer.WriteEvent(&wire, ev); err != nil {
			t.Fatal(err)
		}
	}
	if bytes.Contains(wire.Bytes(), []byte("private-answer")) {
		t.Fatal("plaintext in logs")
	}
	replay := bytes.Clone(wire.Bytes())
	result, err := readAskResult(&wire, reader, nil)
	if err != nil || result.Summary != "private-answer" {
		t.Fatalf("result: %v %v", result, err)
	}
	for _, bad := range [][]byte{replay, []byte(`{"type":"result"}`), []byte(`"YQ=="`)} {
		if _, err := readAskResult(bytes.NewReader(bad), reader, nil); err == nil {
			t.Fatal("invalid event accepted")
		}
	}
}
