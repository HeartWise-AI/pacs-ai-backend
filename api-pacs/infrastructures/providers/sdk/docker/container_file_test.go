package docker

import (
	"archive/tar"
	"bytes"
	"testing"
)

func tarOf(t *testing.T, name string, body []byte) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &buffer
}

func TestReadSingleTarFile(t *testing.T) {
	data, err := readSingleTarFile(tarOf(t, "model_info.json", []byte(`{"modelId":"x"}`)), "model_info.json")
	if err != nil || string(data) != `{"modelId":"x"}` {
		t.Fatalf("got %q %v", data, err)
	}
	if _, err := readSingleTarFile(tarOf(t, "other.json", []byte(`{}`)), "model_info.json"); err == nil {
		t.Fatal("a missing file must fail")
	}
	big := bytes.Repeat([]byte("a"), int(maxContainerFileBytes)+1)
	if _, err := readSingleTarFile(tarOf(t, "model_info.json", big), "model_info.json"); err != ErrContainerFileTooLarge {
		t.Fatalf("expected the size limit, got %v", err)
	}
}
