package pipelines

import (
	"log"

	"distancedesktop/captured/frame"
)

// A hardware plane can have a different modifier from the main image, and
// appear long after negotiation. Try its alternate representation lazily.
// If neither works, keep video running and report the transition once.
type cursorOverlay struct {
	missing bool
}

func (o *cursorOverlay) compose(c *frame.Cursor, draw func(*frame.Cursor) error) error {
	if c == nil {
		return draw(nil)
	}
	err := draw(c)
	if err != nil && c.Fallback != nil {
		if alt := c.Fallback(); alt != nil {
			err = draw(alt)
		}
	}
	if err == nil {
		o.missing = false
		return nil
	}
	if retry := draw(nil); retry != nil {
		return retry
	}
	if !o.missing {
		log.Printf("capture continues without a cursor: %v", err)
	}
	o.missing = true
	return nil
}
