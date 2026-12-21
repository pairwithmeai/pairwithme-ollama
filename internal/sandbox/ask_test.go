package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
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
	result, err := readAskResult(strings.NewReader("{\"type\":\"heartbeat\"}\n{\"type\":\"result\",\"result\":{\"outcome\":\"done\",\"summary\":\"answer\"}}\n"), nil)
	if err != nil || result.Outcome != OutcomeDone || result.Summary != "answer" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if _, err := readAskResult(strings.NewReader(`{"type":"result"}`), nil); err == nil {
		t.Fatal("missing result was accepted")
	}
}
