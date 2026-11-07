package modelmetadata

import (
	"errors"
	"io"
	"io/fs"
)

type fileAccessError struct{ error }

func (e *fileAccessError) Unwrap() error { return e.error }

// FileAccessError preserves the origin of filesystem failures before a
// recognizer turns them into diagnostic text. Missing/truncated content is
// still a model-content issue. The original error text and identity survive.
func FileAccessError(err error) error {
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	return &fileAccessError{err}
}

func IsAccessFailure(err error) bool {
	var access *fileAccessError
	return errors.As(err, &access) || errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrOutsideScope)
}
