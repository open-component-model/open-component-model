package internal

import (
	"encoding/json/jsontext"
	"time"
)

// FormatOCICreated returns the value of the v1.LabelOCICreated label for t, in the only
// form v1.ParseOCICreated accepts.
// The date is stored in UTC and to the second, so the label holds exactly the text
// that goes into the manifest annotation and the manifest can be rebuilt from it.
func FormatOCICreated(t time.Time) jsontext.Value {
	return jsontext.Value(`"` + t.UTC().Truncate(time.Second).Format(time.RFC3339) + `"`)
}
