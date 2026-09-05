package store

import "testing"

func TestSetGet(t *testing.T) {
	s := New()

	// Missing key: value zero, ok=false.
	if _, ok := s.Get("nope"); ok {
		t.Fatalf("expected missing key to report ok=false")
	}

	s.Set("foo", "bar")
	got, ok := s.Get("foo")
	if !ok || got != "bar" {
		t.Fatalf("Get(foo) = %q,%v; want \"bar\",true", got, ok)
	}

	// Set overwrites.
	s.Set("foo", "baz")
	if got, _ := s.Get("foo"); got != "baz" {
		t.Fatalf("after overwrite Get(foo) = %q; want \"baz\"", got)
	}
}

// TestEmptyValueVsMissing pins down the distinction the RESP nil reply relies
// on: an empty-string value is PRESENT (ok=true), which is different from a
// missing key (ok=false).
func TestEmptyValueVsMissing(t *testing.T) {
	s := New()
	s.Set("empty", "")
	if got, ok := s.Get("empty"); !ok || got != "" {
		t.Fatalf("Get(empty) = %q,%v; want \"\",true", got, ok)
	}
	if _, ok := s.Get("absent"); ok {
		t.Fatalf("absent key should report ok=false")
	}
}

func TestDelete(t *testing.T) {
	s := New()
	s.Set("k", "v")

	if !s.Delete("k") {
		t.Fatalf("Delete of existing key should return true")
	}
	if _, ok := s.Get("k"); ok {
		t.Fatalf("key should be gone after Delete")
	}
	// Deleting a missing key is a no-op returning false, not an error.
	if s.Delete("k") {
		t.Fatalf("Delete of missing key should return false")
	}
}
