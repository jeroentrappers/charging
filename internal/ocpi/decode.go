package ocpi

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

// Unmarshal decodes an OCPI document. Unlike json.Unmarshal it accepts
// timestamps without a zone designator ("2015-06-29T20:39:09"), which OCPI
// allows and defines as UTC, and empty ones. time.Time rejects both, and one
// such record would otherwise fail a whole national feed.
//
// The rewrite only runs once strict decoding has tripped over a timestamp, so a
// normal feed pays nothing for it.
func Unmarshal[T any](data []byte) (T, error) {
	var v T
	err := json.Unmarshal(data, &v)
	var pe *time.ParseError
	if err == nil || !errors.As(err, &pe) {
		return v, err
	}
	data = zonelessTime.ReplaceAll(data, []byte(`"${1}Z"`))
	data = emptyTime.ReplaceAll(data, []byte(`${1}null`))
	var again T
	err = json.Unmarshal(data, &again)
	return again, err
}

var (
	zonelessTime = regexp.MustCompile(`"(\d{4}-\d\d-\d\d[Tt]\d\d:\d\d:\d\d(?:\.\d+)?)"`)
	emptyTime    = regexp.MustCompile(`("(?:last_updated|lastUpdated|modifiedAt|timestamp)"\s*:\s*)""`)
)
