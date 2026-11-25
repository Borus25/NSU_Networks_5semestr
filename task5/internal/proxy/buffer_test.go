package proxy

import "testing"

func TestBufferAppendCompactsWhenTailIsTooShort(t *testing.T) {
	b := newBuffer(8)
	if !b.Append([]byte("abcdef")) {
		t.Fatal("initial append failed")
	}
	b.Consume(4) // В очереди "ef"; справа 2 свободных байта, всего 6.

	if !b.Append([]byte("12345")) {
		t.Fatal("append failed despite enough total space")
	}
	if got := string(b.Bytes()); got != "ef12345" {
		t.Fatalf("buffer = %q, want %q", got, "ef12345")
	}
}
