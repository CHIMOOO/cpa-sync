package secure

import (
	"strconv"
	"testing"
	"time"
)

func TestSignVerifySealOpen(t *testing.T) {
	keys, err := Derive("a-shared-secret-long-enough-0001")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := Derive("a-shared-secret-long-enough-0002")
	now := time.Now()
	ts := now.Unix()
	sig := keys.Sign("GET", "/api/sync/snapshot?after=3", "intranet", ts, nil)
	if err := keys.Verify("GET", "/api/sync/snapshot?after=3", "intranet", strconv.FormatInt(ts, 10), sig, nil, now); err != nil {
		t.Fatalf("Verify = %v", err)
	}
	if keys.Verify("GET", "/api/sync/snapshot?after=4", "intranet", strconv.FormatInt(ts, 10), sig, nil, now) == nil {
		t.Fatal("a changed query verified")
	}
	if other.Verify("GET", "/api/sync/snapshot?after=3", "intranet", strconv.FormatInt(ts, 10), sig, nil, now) == nil {
		t.Fatal("another secret verified")
	}
	if keys.Verify("GET", "/api/sync/snapshot?after=3", "intranet", strconv.FormatInt(ts, 10), sig, nil, now.Add(10*time.Minute)) == nil {
		t.Fatal("an old request verified")
	}

	sealed, err := keys.Seal([]byte("sk-secret"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := keys.Open(sealed)
	if err != nil || string(plain) != "sk-secret" {
		t.Fatalf("Open = %q, %v", plain, err)
	}
	if _, err := other.Open(sealed); err == nil {
		t.Fatal("another secret decrypted the snapshot")
	}
	if _, err := Derive("short"); err == nil {
		t.Fatal("short secret accepted")
	}
}
