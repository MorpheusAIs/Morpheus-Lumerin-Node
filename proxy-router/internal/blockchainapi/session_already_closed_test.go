package blockchainapi

import (
	"errors"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// TestIsSessionAlreadyClosed covers the string shapes a non-decoding RPC
// provider can surface for a close on an already-closed session.
func TestIsSessionAlreadyClosed(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"abi error name", errors.New("execution reverted: SessionAlreadyClosed"), true},
		{"lowercase name", errors.New("sessionalreadyclosed"), true},
		{"human readable", errors.New("session already closed"), true},
		{"unrelated revert", errors.New("execution reverted: SessionBidNotFound"), false},
		{"insufficient allowance", errors.New("insufficient allowance"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSessionAlreadyClosed(tc.err); got != tc.want {
				t.Fatalf("isSessionAlreadyClosed(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestClassifyCloseSessionErrorAlreadyClosed asserts the already-closed revert
// classifies as ErrSessionAlreadyClosed and that errors.Is survives the
// WrapError chain the controller actually inspects.
func TestClassifyCloseSessionErrorAlreadyClosed(t *testing.T) {
	raw := errors.New("execution reverted: SessionAlreadyClosed")
	if !isExecutionReverted(raw) {
		t.Fatal("precondition: raw error must be treated as a revert so the retry loop is reached")
	}
	classified := classifyCloseSessionError(raw)
	if !errors.Is(classified, ErrSessionAlreadyClosed) {
		t.Fatalf("classified error must wrap ErrSessionAlreadyClosed, got %v", classified)
	}
	serviceErr := lib.WrapError(ErrSendTx, classified)
	if !errors.Is(serviceErr, ErrSessionAlreadyClosed) {
		t.Fatalf("controller-visible error must still match ErrSessionAlreadyClosed, got %v", serviceErr)
	}
	if !errors.Is(serviceErr, ErrSendTx) {
		t.Fatalf("controller-visible error must still match ErrSendTx, got %v", serviceErr)
	}
}

// TestClassifyCloseSessionErrorPrecedence guards that the new case does not
// swallow existing gas/allowance classifications.
func TestClassifyCloseSessionErrorPrecedence(t *testing.T) {
	if errors.Is(classifyCloseSessionError(errors.New("insufficient funds for gas")), ErrSessionAlreadyClosed) {
		t.Fatal("gas error must not classify as already-closed")
	}
	if errors.Is(classifyCloseSessionError(errors.New("insufficient allowance")), ErrSessionAlreadyClosed) {
		t.Fatal("allowance error must not classify as already-closed")
	}
}
