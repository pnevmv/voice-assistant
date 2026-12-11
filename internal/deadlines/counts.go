package deadlines

import (
	"fmt"
	"sort"
	"strings"
)

// Counts says what one extraction run did to what the model returned. Summed over the
// documents of a crawl (Add) it shows systematic errors of a model or a prompt: a repair
// that fires on every document is a prompt to fix, not a document to fix. A metric later.
type Counts struct {
	Candidates int            // what the model returned
	Dropped    int            // not stored: event or audience outside the vocabulary, bad date
	Rows       int            // stored (valid or failed) after dropping restated cut-offs
	Repairs    map[string]int // Repair* kind -> times applied
	Failed     map[string]int // failure kind -> rows stored but never served
}

// NewCounts returns zero Counts with usable maps.
func NewCounts() Counts { return Counts{Repairs: map[string]int{}, Failed: map[string]int{}} }

// Add sums o into c.
func (c *Counts) Add(o Counts) {
	if c.Repairs == nil {
		c.Repairs = map[string]int{}
	}
	if c.Failed == nil {
		c.Failed = map[string]int{}
	}
	c.Candidates += o.Candidates
	c.Dropped += o.Dropped
	c.Rows += o.Rows
	for k, v := range o.Repairs {
		c.Repairs[k] += v
	}
	for k, v := range o.Failed {
		c.Failed[k] += v
	}
}

// String is the one-line report.
func (c Counts) String() string {
	return fmt.Sprintf("candidates=%d dropped=%d rows=%d repairs[%s] failed[%s]", c.Candidates, c.Dropped, c.Rows, kv(c.Repairs), kv(c.Failed))
}

func kv(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

// problemKind classifies a Validate/Check problem message.
func problemKind(p string) string {
	switch {
	case strings.Contains(p, "verbatim"):
		return "quote_not_verbatim"
	case strings.Contains(p, "not written in the quote"), strings.Contains(p, "not found in the quote"):
		return "date_not_in_quote"
	case strings.Contains(p, "time_of_day"):
		return "time_not_in_quote"
	}
	return "other"
}
