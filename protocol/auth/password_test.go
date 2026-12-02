package auth

import (
	"testing"

	"shingo/protocol/testutil"
)

func TestCheckPassword(t *testing.T) {
	t.Parallel()
	hash, err := HashPassword("correct-password")
	testutil.MustNoErr(t, err, "HashPassword")

	tests := []struct {
		name     string
		hash     string
		password string
		want     bool
	}{
		{"correct password", hash, "correct-password", true},
		{"wrong password", hash, "wrong-password", false},
		{"empty hash", "", "anything", false},
		{"empty password", hash, "", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckPassword(tc.hash, tc.password)
			if got != tc.want {
				t.Errorf("CheckPassword(%q, %q) = %v, want %v", tc.hash, tc.password, got, tc.want)
			}
		})
	}
}

func TestHashPassword(t *testing.T) {
	t.Parallel()
	hash, err := HashPassword("test-password")
	testutil.MustNoErr(t, err, "HashPassword")
	if len(hash) == 0 {
		t.Fatal("HashPassword returned empty hash")
	}
	if !CheckPassword(hash, "test-password") {
		t.Error("CheckPassword failed for hash produced by HashPassword")
	}
}
