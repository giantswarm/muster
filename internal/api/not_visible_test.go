package api

import (
	"errors"
	"fmt"
	"testing"
)

func TestNotVisible(t *testing.T) {
	if NotVisible(nil) != nil {
		t.Error("NotVisible(nil) is not nil")
	}
	cause := &CallerAuthenticationError{Message: "sign in again"}
	err := NotVisible(fmt.Errorf("tool not found: x_a_b. %w", cause))
	if err.Error() != "tool not found: x_a_b. sign in again" {
		t.Errorf("text changed: %q", err.Error())
	}
	if !errors.Is(err, ErrNotVisible) {
		t.Error("errors.Is(err, ErrNotVisible) = false")
	}
	var auth *CallerAuthenticationError
	if !errors.As(err, &auth) || auth != cause {
		t.Error("the cause is no longer in the chain")
	}
	if errors.Is(errors.New("tool not found: x_a_b"), ErrNotVisible) {
		t.Error("an unmarked error counts as not visible")
	}
}
