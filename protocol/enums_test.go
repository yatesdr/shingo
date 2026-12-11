package protocol

import (
	"testing"

	"shingo/protocol/testutil"
)

// stubEnum is a local string-enum type used only in this test file.
type stubEnum string

const stubFoo stubEnum = "foo"

func TestScanEnum(t *testing.T) {
	t.Run("string", func(t *testing.T) {
		var s stubEnum
		testutil.MustNoErr(t, ScanEnum(&s, "bar"), "unexpected error")
		if s != "bar" {
			t.Fatalf("got %q, want %q", s, "bar")
		}
	})

	t.Run("bytes", func(t *testing.T) {
		var s stubEnum
		testutil.MustNoErr(t, ScanEnum(&s, []byte("baz")), "unexpected error")
		if s != "baz" {
			t.Fatalf("got %q, want %q", s, "baz")
		}
	})

	t.Run("nil", func(t *testing.T) {
		s := stubFoo
		testutil.MustNoErr(t, ScanEnum(&s, nil), "unexpected error")
		if s != "" {
			t.Fatalf("got %q, want empty", s)
		}
	})

	t.Run("invalid_type", func(t *testing.T) {
		var s stubEnum
		err := ScanEnum(&s, 42)
		if err == nil {
			t.Fatal("expected error for int input")
		}
	})

	t.Run("works_with_Status", func(t *testing.T) {
		var s Status
		testutil.MustNoErr(t, ScanEnum(&s, "dispatched"), "unexpected error")
		if s != StatusDispatched {
			t.Fatalf("got %q, want %q", s, StatusDispatched)
		}
	})
}

func TestValueEnum(t *testing.T) {
	t.Run("non_empty", func(t *testing.T) {
		v, err := ValueEnum(stubFoo)
		testutil.MustNoErr(t, err, "unexpected error")
		if v != "foo" {
			t.Fatalf("got %v, want %q", v, "foo")
		}
	})

	t.Run("empty", func(t *testing.T) {
		v, err := ValueEnum(stubEnum(""))
		testutil.MustNoErr(t, err, "unexpected error")
		if v != "" {
			t.Fatalf("got %v, want empty string", v)
		}
	})

	t.Run("works_with_SwapMode", func(t *testing.T) {
		v, err := ValueEnum(SwapModeTwoRobot)
		testutil.MustNoErr(t, err, "unexpected error")
		if v != "two_robot" {
			t.Fatalf("got %v, want %q", v, "two_robot")
		}
	})
}
