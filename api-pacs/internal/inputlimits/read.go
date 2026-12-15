package inputlimits

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
)

const readChunkBytes = 32 << 10

var (
	// ErrReadLimitExceeded reports a bounded read or listing that went past its
	// configured limit. Errors returned by a ReadBudget should wrap it.
	ErrReadLimitExceeded = errors.New("read exceeds configured limit")
	// ErrDeclaredLengthMismatch reports a body that does not match its Content-Length.
	ErrDeclaredLengthMismatch = errors.New("body does not match its declared length")
)

// ReadBudget is charged with every chunk a bounded read takes before the
// chunk is kept; the read stops at the first error Charge returns.
type ReadBudget interface {
	Charge(n int64) error
}

// ReadAll reads reader to EOF, keeping only what budget accepts. A
// Content-Length the budget cannot take is refused before the body is read.
func ReadAll(reader io.Reader, contentLength string, budget ReadBudget) ([]byte, error) {
	if declared, err := strconv.ParseInt(strings.TrimSpace(contentLength), 10, 64); err == nil && declared >= 0 {
		return readDeclared(reader, declared, budget)
	}

	var data bytes.Buffer
	chunk := make([]byte, readChunkBytes)
	for {
		n, err := reader.Read(chunk)
		if n > 0 {
			if chargeErr := budget.Charge(int64(n)); chargeErr != nil {
				return nil, chargeErr
			}
			data.Write(chunk[:n])
		}
		if err == io.EOF {
			return data.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func readDeclared(reader io.Reader, declared int64, budget ReadBudget) ([]byte, error) {
	if err := budget.Charge(declared); err != nil {
		return nil, err
	}
	data := make([]byte, declared)
	if _, err := io.ReadFull(reader, data); err != nil {
		if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrDeclaredLengthMismatch
		}
		return nil, err
	}
	if extra, err := io.CopyN(io.Discard, reader, 1); extra > 0 {
		return nil, ErrDeclaredLengthMismatch
	} else if err != io.EOF {
		return nil, err
	}
	return data, nil
}
