package api

import "errors"

// ErrNotVisible is in the chain of the error for a tool that exists but
// whose server the caller may not see.
var ErrNotVisible = errors.New("the caller may not see the tool's server")

// NotVisible marks err as the error for a tool whose server the caller may
// not see. Its text stays err's; errors.Is(err, ErrNotVisible) holds.
func NotVisible(err error) error {
	if err == nil {
		return nil
	}
	return notVisibleError{err: err}
}

type notVisibleError struct{ err error }

func (e notVisibleError) Error() string   { return e.err.Error() }
func (e notVisibleError) Unwrap() []error { return []error{e.err, ErrNotVisible} }
