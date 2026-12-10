package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func parseIssueMetadata(raw string) (map[string]IssueMetadataRule, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var rules map[string]IssueMetadataRule
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if !json.Valid([]byte(raw)) {
		return nil, errors.New("expected one JSON object")
	}
	if err := d.Decode(&rules); err != nil {
		return nil, err
	}
	for label, rule := range rules {
		if strings.TrimSpace(label) == "" || len(rule.Fields) > 25 {
			return nil, errors.New("each rule needs a label and can set up to 25 fields")
		}
		for id, value := range rule.Fields {
			if id <= 0 || !validIssueFieldValue(value) {
				return nil, fmt.Errorf("invalid issue field ID or value in rule %q", label)
			}
		}
	}
	return rules, nil
}

func validIssueFieldValue(raw json.RawMessage) bool {
	var value any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		return false
	}
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value) != ""
	case json.Number:
		return true
	case []any:
		for _, option := range value {
			name, ok := option.(string)
			if !ok || strings.TrimSpace(name) == "" {
				return false
			}
		}
		return len(value) > 0
	default:
		return false
	}
}
