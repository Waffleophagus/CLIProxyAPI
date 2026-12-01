package helps

import (
	"bytes"
	"strings"

	"github.com/tidwall/gjson"
)

// maxImageStreamPendingFrame bounds the bytes buffered for one incomplete SSE
// frame. Completed-image frames carry base64 image data, so the bound is generous.
const maxImageStreamPendingFrame = 64 << 20

// ImageStreamCompletionCounter counts completed-image events in an OpenAI image
// SSE stream. An event counts only once the frame that carries it is complete
// (terminated by a blank line), so a read that ends partway through a
// completed-image frame does not advance the count.
type ImageStreamCompletionCounter struct {
	pending  []byte
	scanFrom int
	skipping bool
}

// Feed consumes the next stream chunk and returns how many completed-image
// events finished in it.
func (c *ImageStreamCompletionCounter) Feed(chunk []byte) int64 {
	if c == nil || len(chunk) == 0 {
		return 0
	}
	c.pending = append(c.pending, chunk...)
	var completed int64
	consumed := false
	for {
		end, sepLen := imageStreamFrameEnd(c.pending, c.scanFrom)
		if end < 0 {
			break
		}
		frame := c.pending[:end]
		if c.skipping {
			// The head of this frame was discarded after exceeding the buffer bound.
			c.skipping = false
		} else if imageStreamFrameIsCompleted(frame) {
			completed++
		}
		c.pending = c.pending[end+sepLen:]
		c.scanFrom = 0
		consumed = true
	}
	if len(c.pending) > maxImageStreamPendingFrame {
		c.pending = nil
		c.skipping = true
	}
	// Resume the separator search just before the unscanned tail so a separator
	// split across reads is still found without rescanning the whole frame.
	c.scanFrom = len(c.pending) - 3
	if c.scanFrom < 0 {
		c.scanFrom = 0
	}
	// Keep appending into the open frame's buffer; copy only the leftover after
	// frames were consumed so the completed frames' storage can be released.
	if len(c.pending) == 0 {
		c.pending = nil
	} else if consumed {
		c.pending = bytes.Clone(c.pending)
	}
	return completed
}

func imageStreamFrameEnd(data []byte, from int) (int, int) {
	if from >= len(data) {
		return -1, 0
	}
	lf := bytes.Index(data[from:], []byte("\n\n"))
	crlf := bytes.Index(data[from:], []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return -1, 0
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return from + crlf, 4
	default:
		return from + lf, 2
	}
}

func imageStreamFrameIsCompleted(frame []byte) bool {
	var eventName string
	var data []byte
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			eventName = strings.TrimSpace(string(line[len("event:"):]))
		case bytes.HasPrefix(line, []byte("data:")):
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimSpace(line[len("data:"):])...)
		}
	}
	// A completed image always carries its JSON payload; a frame without valid
	// data cannot have delivered an image, whatever its event name says.
	if len(data) == 0 || !gjson.ValidBytes(data) {
		return false
	}
	eventType := eventName
	if t := gjson.GetBytes(data, "type").String(); t != "" {
		eventType = t
	}
	return eventType == "image_generation.completed" || eventType == "image_edit.completed"
}
