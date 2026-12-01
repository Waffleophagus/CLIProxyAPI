package helps

import "testing"

func TestImageStreamCompletionCounter_CountsOnlyCompleteFrames(t *testing.T) {
	var c ImageStreamCompletionCounter
	// The completed event's type arrives, but the frame (with its image data) does not end yet.
	if got := c.Feed([]byte("event: image_generation.partial_image\ndata: {\"type\":\"image_generation.partial_image\"}\n\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"AAAA")); got != 0 {
		t.Fatalf("partial completed frame counted: got %d, want 0", got)
	}
	if got := c.Feed([]byte("BBBB\"}\n")); got != 0 {
		t.Fatalf("frame without blank-line terminator counted: got %d, want 0", got)
	}
	if got := c.Feed([]byte("\n")); got != 1 {
		t.Fatalf("separator split across reads: got %d, want 1", got)
	}
}

func TestImageStreamCompletionCounter_FormatsAndEventNames(t *testing.T) {
	var c ImageStreamCompletionCounter
	stream := "data: {\"type\" : \"image_edit.completed\"}\r\n\r\n" + // whitespace around the separator, CRLF frames
		"event: image_generation.completed\ndata: {\"b64_json\":\"x\"}\n\n" + // type only in the event name
		"data: {\"type\":\"image_generation.partial_image\"}\n\n" +
		"event: image_generation.completed\n\n" + // no data: not a delivered image
		"event: image_generation.completed\ndata: {\"b64_json\":\"trunc\n\n" // malformed data
	if got := c.Feed([]byte(stream)); got != 2 {
		t.Fatalf("got %d completed events, want 2", got)
	}
}

func TestImageStreamCompletionCounter_ByteByByte(t *testing.T) {
	var c ImageStreamCompletionCounter
	stream := []byte("data: {\"type\":\"image_generation.completed\"}\n\ndata: {\"type\":\"image_generation.completed\"}\n\n")
	var total int64
	for i := range stream {
		total += c.Feed(stream[i : i+1])
	}
	if total != 2 {
		t.Fatalf("got %d completed events, want 2", total)
	}
}

func TestImageStreamCompletionCounter_LargeFrameDoesNotCopyPerChunk(t *testing.T) {
	var c ImageStreamCompletionCounter
	if got := c.Feed([]byte(`data: {"type":"image_generation.completed","b64_json":"`)); got != 0 {
		t.Fatalf("got %d, want 0", got)
	}
	chunk := make([]byte, 4096)
	for i := range chunk {
		chunk[i] = 'A'
	}
	allocs := testing.AllocsPerRun(256, func() { c.Feed(chunk) })
	// Appending into the open frame is amortized; a per-chunk clone would allocate every call.
	if allocs > 0.5 {
		t.Fatalf("Feed allocated %.2f times per chunk while the frame is open; want amortized appends", allocs)
	}
	if got := c.Feed([]byte("\"}\n\n")); got != 1 {
		t.Fatalf("got %d completed events, want 1", got)
	}
}
