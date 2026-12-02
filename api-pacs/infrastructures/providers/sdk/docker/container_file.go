package docker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"

	"github.com/moby/moby/client"
)

// maxContainerFileBytes bounds what ReadContainerFile returns: model metadata
// files are a few kB.
const maxContainerFileBytes int64 = 1 << 20

// ErrContainerFileTooLarge is returned for a file above the read limit.
var ErrContainerFileTooLarge = errors.New("container file exceeds the read limit")

// ReadContainerFile returns one regular file from a container's filesystem.
// It works on stopped containers (Docker serves the archive from the
// container's layers) and never starts or modifies the container.
func (d *DockerSDK) ReadContainerFile(ctx context.Context, containerID, filePath string) ([]byte, error) {
	if containerID == "" || filePath == "" || !path.IsAbs(filePath) {
		return nil, fmt.Errorf("invalid container file request")
	}
	result, err := d.Client.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: filePath})
	if err != nil {
		return nil, err
	}
	defer result.Content.Close()
	return readSingleTarFile(result.Content, path.Base(filePath))
}

// readSingleTarFile reads the named regular file from a Docker archive stream.
func readSingleTarFile(stream io.Reader, name string) ([]byte, error) {
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("file %s not found in container archive", name)
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg || path.Base(header.Name) != name {
			continue
		}
		if header.Size > maxContainerFileBytes {
			return nil, ErrContainerFileTooLarge
		}
		data, err := io.ReadAll(io.LimitReader(reader, maxContainerFileBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxContainerFileBytes {
			return nil, ErrContainerFileTooLarge
		}
		return data, nil
	}
}
