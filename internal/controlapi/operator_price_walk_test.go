package controlapi

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// The operator's rate in the price tests, and where it was quoted. A served
// document that must not state the rate is searched with operatorPrice, never
// with a substring of the whole body: a body holds timestamps, digests and
// signatures, and a short number such as 0.83 turns up inside a nanosecond
// fraction about once in a hundred runs.
const (
	operatorRate       = "7919.4137"
	operatorRateSource = "api.runpod.io"
)

// operatorRateStated finds the rate's whole dollars standing as a number of
// their own, however the cents are rounded or the thousands are grouped.
// Inside a longer run of letters and digits (a digest, a signature, an
// identifier) the same four digits are not a price.
var operatorRateStated = regexp.MustCompile(`(^|[^0-9A-Za-z+/_-])7,?919([^0-9A-Za-z+/_-]|$)`)

// operatorPrice decodes each served JSON document and returns the path of
// every string or number that states the operator's rate or its source. It
// reads every leaf but one kind: a field named *_at that holds an RFC 3339
// time. A string that itself holds a JSON object or array is decoded and read
// the same way.
func operatorPrice(t *testing.T, documents ...string) []string {
	t.Helper()
	var found []string
	for index, document := range documents {
		decoder := json.NewDecoder(strings.NewReader(document))
		decoder.UseNumber()
		var decoded any
		if err := decoder.Decode(&decoded); err != nil {
			t.Fatalf("document %d is not JSON: %v: %s", index, err, document)
		}
		walkForOperatorPrice(fmt.Sprintf("document %d", index), "", decoded, &found)
	}
	sort.Strings(found)
	return found
}

func walkForOperatorPrice(path, key string, value any, found *[]string) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			walkForOperatorPrice(path+"."+name, name, child, found)
		}
	case []any:
		for index, child := range typed {
			walkForOperatorPrice(fmt.Sprintf("%s[%d]", path, index), key, child, found)
		}
	case json.Number:
		if operatorRateStated.MatchString(typed.String()) {
			*found = append(*found, path)
		}
	case string:
		if strings.HasSuffix(key, "_at") {
			if _, err := time.Parse(time.RFC3339Nano, typed); err == nil {
				return
			}
		}
		if trimmed := strings.TrimSpace(typed); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			decoder := json.NewDecoder(strings.NewReader(trimmed))
			decoder.UseNumber()
			var nested any
			if err := decoder.Decode(&nested); err == nil && !decoder.More() {
				walkForOperatorPrice(path+"(json)", key, nested, found)
				return
			}
		}
		if operatorRateStated.MatchString(typed) || strings.Contains(typed, operatorRateSource) {
			*found = append(*found, path)
		}
	}
}

// The walk finds the rate in every form a document could state it, and finds
// none in the values that only happen to hold its digits.
func TestOperatorPriceWalk(t *testing.T) {
	for _, stated := range []string{
		`{"cost":{"hourly":7919.4137}}`,
		`{"cost":{"hourly":7919.41}}`,
		`{"cost":{"hourly":7919}}`,
		`{"cost":{"hourly":"7919.4137"}}`,
		`{"summary":"about $7,919 an hour"}`,
		`{"summary":"$7919.41/h on one L4"}`,
		`{"rows":[{"note":"7919"}]}`,
		`{"rows":[{"note":"hourly=7919.41"}]}`,
		`{"source":"https://api.runpod.io/graphql"}`,
		`{"payload_json":"{\"benchmarks\":[{\"cost\":{\"hourly\":7919.4137,\"observed_at\":\"2026-11-29T14:42:20Z\"}}]}"}`,
		`{"observed_at":"priced at 7919.4137"}`,
		`{"updated":"2026-11-29T14:42:20Z at 7919.41"}`,
	} {
		if found := operatorPrice(t, stated); len(found) != 1 {
			t.Fatalf("%s: found %v, want one place", stated, found)
		}
	}
	for _, silent := range []string{
		`{"capacity_observed_at":"2026-11-29T14:42:20.837919602Z"}`,
		`{"created_at":"2026-11-29T14:42:20.7919Z","hourly":3301.7129}`,
		`{"observed":"2026-11-29T14:42:20.7919Z"}`,
		`{"digest":"sha256:7919a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d77919"}`,
		`{"signature":"q0I5cWfX7919/tKDAfUOt+7919","key_id":"sha256:0cd965a67919"}`,
		`{"id":"3f2b7919-7919-4a1c-9b7e-791979197919","requests":17919,"tokens":79190}`,
		`{"payload_json":"{\"issued_at\":\"2026-11-29T14:42:20.7919Z\",\"digest\":\"7919abcd\"}"}`,
	} {
		if found := operatorPrice(t, silent); len(found) != 0 {
			t.Fatalf("%s: found a price at %v", silent, found)
		}
	}
}
