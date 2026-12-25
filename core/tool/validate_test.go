package tool_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
)

func TestValidate_TypeKeywords(t *testing.T) {
	tests := []struct {
		name    string
		schema  map[string]any
		input   string
		wantErr bool
	}{
		{
			name:   "number accepts a number",
			schema: map[string]any{"type": "number"},
			input:  `42`,
		},
		{
			name:    "number rejects a string",
			schema:  map[string]any{"type": "number"},
			input:   `"42"`,
			wantErr: true,
		},
		{
			name:    "integer rejects a string",
			schema:  map[string]any{"type": "integer"},
			input:   `"42"`,
			wantErr: true,
		},
		{
			name:   "integer accepts an integral float",
			schema: map[string]any{"type": "integer"},
			input:  `42.0`,
		},
		{
			name:    "integer rejects a fraction",
			schema:  map[string]any{"type": "integer"},
			input:   `42.5`,
			wantErr: true,
		},
		{
			name:    "minimum rejects a string",
			schema:  map[string]any{"type": "number", "minimum": 5},
			input:   `"42"`,
			wantErr: true,
		},
		{
			name:   "minimum evaluates a number",
			schema: map[string]any{"type": "number", "minimum": 5},
			input:  `42`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tool.Validate(tc.schema, []byte(tc.input))
			if tc.wantErr {
				if !errors.Is(err, tool.ErrInvalidInput) {
					t.Fatalf("Validate(%s) = %v, want ErrInvalidInput", tc.input, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate(%s) = %v", tc.input, err)
			}
		})
	}
}

func TestValidate_RejectsTrailingData(t *testing.T) {
	err := tool.Validate(map[string]any{"type": "object"}, []byte(`{"a":1} garbage`))
	if !errors.Is(err, tool.ErrInvalidInput) {
		t.Fatalf("Validate = %v, want ErrInvalidInput", err)
	}
}

func TestValidate_ComparesNumbersNumerically(t *testing.T) {
	schema := map[string]any{"enum": []any{json.Number("1.0"), json.Number("2")}}
	for _, input := range []string{`1`, `1.0`, `2`} {
		if err := tool.Validate(schema, []byte(input)); err != nil {
			t.Errorf("Validate(%s) = %v", input, err)
		}
	}
	if err := tool.Validate(schema, []byte(`3`)); !errors.Is(err, tool.ErrInvalidInput) {
		t.Errorf("Validate(3) = %v, want ErrInvalidInput", err)
	}
}

func TestValidate_ObjectErrorsAreDeterministic(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"c": map[string]any{"type": "integer"},
			"b": map[string]any{"type": "integer"},
			"a": map[string]any{"type": "integer"},
		},
	}
	input := []byte(`{"c":"x","b":"y","a":"z"}`)

	var first string
	for range 50 {
		err := tool.Validate(schema, input)
		if err == nil {
			t.Fatal("expected a validation error")
		}
		if first == "" {
			first = err.Error()
			continue
		}
		if err.Error() != first {
			t.Fatalf("validation error is nondeterministic: %q then %q", first, err.Error())
		}
	}
	if !strings.Contains(first, "$.a") {
		t.Errorf("error should report the first property in sorted order: %v", first)
	}
}

func TestValidate_AdditionalPropertiesErrorIsDeterministic(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
	}
	input := []byte(`{"c":1,"b":2,"a":3}`)

	var first string
	for range 50 {
		err := tool.Validate(schema, input)
		if err == nil {
			t.Fatal("expected a validation error")
		}
		if first == "" {
			first = err.Error()
			continue
		}
		if err.Error() != first {
			t.Fatalf("validation error is nondeterministic: %q then %q", first, err.Error())
		}
	}
	if !strings.Contains(first, `"a"`) {
		t.Errorf("error should report the first property in sorted order: %v", first)
	}
}

func TestValidate_AllOfMalformedBranchFailsClosed(t *testing.T) {
	err := tool.Validate(map[string]any{
		"allOf": []any{"not a schema"},
	}, []byte(`1`))
	if !errors.Is(err, tool.ErrInvalidInput) {
		t.Fatalf("Validate = %v, want ErrInvalidInput", err)
	}
}

func TestValidate_SchemaCombinations(t *testing.T) {
	// An integer in [0, 10] matches both branches. A fraction matches
	// only the range, and an integer outside it matches only the type.
	branches := []any{
		map[string]any{"type": "integer"},
		map[string]any{"type": "number", "minimum": 0, "maximum": 10},
	}
	for _, tc := range []struct {
		keyword        string
		valid, invalid []string
	}{
		{"allOf", []string{"0", "10"}, []string{"1.5", "-1", "11", "null"}},
		{"anyOf", []string{"0", "1.5", "-1"}, []string{"11.5", "null"}},
		{"oneOf", []string{"1.5", "-1"}, []string{"0", "11.5", "null"}},
	} {
		t.Run(tc.keyword, func(t *testing.T) {
			checkInputs(t, map[string]any{tc.keyword: branches}, tc.valid, tc.invalid)
		})
	}
}

func TestValidate_SchemaCombinationsTypedMapSlice(t *testing.T) {
	branches := []map[string]any{
		{"type": "integer"},
		{"type": "number", "minimum": 0, "maximum": 10},
	}
	for _, tc := range []struct {
		keyword        string
		valid, invalid []string
	}{
		{"allOf", []string{"0", "10"}, []string{"1.5", "-1", "11", "null"}},
		{"anyOf", []string{"0", "1.5", "-1"}, []string{"11.5", "null"}},
		{"oneOf", []string{"1.5", "-1"}, []string{"0", "11.5", "null"}},
	} {
		t.Run(tc.keyword, func(t *testing.T) {
			checkInputs(t, map[string]any{tc.keyword: branches}, tc.valid, tc.invalid)
		})
	}

	t.Run("nil entry in typed map slice handled safely", func(t *testing.T) {
		nilBranches := []map[string]any{nil, {"type": "string"}}
		for _, tc := range []struct {
			keyword        string
			valid, invalid []string
		}{
			{"allOf", nil, []string{`"ok"`, "123"}},
			{"anyOf", []string{`"ok"`}, []string{"123"}},
			{"oneOf", []string{`"ok"`}, []string{"123"}},
		} {
			t.Run(tc.keyword, func(t *testing.T) {
				checkInputs(t, map[string]any{tc.keyword: nilBranches}, tc.valid, tc.invalid)
			})
		}
	})
}

func TestValidate_ValueConstraints(t *testing.T) {
	for _, tc := range []struct {
		name           string
		schema         map[string]any
		valid, invalid []string
	}{
		{
			"nullable boolean", map[string]any{"type": []string{"boolean", "null"}},
			[]string{"true", "false", "null"}, []string{"0", `"false"`},
		},
		{
			"decoded type union", map[string]any{"type": []any{"integer", "string"}},
			[]string{"2", `"two"`}, []string{"2.5", "false"},
		},
		{
			"string enum", map[string]any{"enum": []string{"small", "large"}},
			[]string{`"large"`}, []string{`"Large"`, "1"},
		},
		{
			"numeric const", map[string]any{"const": int64(1)},
			[]string{"1.0", "1e0"}, []string{"2", `"1"`},
		},
		{
			"exclusive bounds", map[string]any{"exclusiveMinimum": float32(0.5), "exclusiveMaximum": uint64(2)},
			[]string{"0.51", "1.99"}, []string{"0.5", "2"},
		},
		{
			"unicode length", map[string]any{"minLength": 2, "maxLength": 3},
			[]string{`"東京"`, `"東京駅"`}, []string{`"東"`, `"東京駅前"`},
		},
		{
			"anchored pattern", map[string]any{"pattern": "^[a-z]{2}$"},
			[]string{`"de"`}, []string{`"DE"`, `"abc"`},
		},
		{
			"array bounds", map[string]any{"type": "array", "minItems": 1, "maxItems": 2},
			[]string{"[1]", "[1,2]"}, []string{"[]", "[1,2,3]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkInputs(t, tc.schema, tc.valid, tc.invalid)
		})
	}
}

func checkInputs(t *testing.T, schema map[string]any, valid, invalid []string) {
	t.Helper()
	for _, input := range valid {
		if err := tool.Validate(schema, []byte(input)); err != nil {
			t.Errorf("Validate(%s) = %v", input, err)
		}
	}
	for _, input := range invalid {
		if err := tool.Validate(schema, []byte(input)); !errors.Is(err, tool.ErrInvalidInput) {
			t.Errorf("Validate(%s) = %v, want ErrInvalidInput", input, err)
		}
	}
}

func TestValidate_AdditionalPropertiesSchema(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(`{
		"type": "object",
		"required": ["unit"],
		"properties": {"unit": {"const": "ms"}},
		"additionalProperties": {"type": "array", "items": {"type": "number", "minimum": 0}}
	}`), &schema); err != nil {
		t.Fatal(err)
	}
	checkInputs(t, schema, []string{`{"unit":"ms","samples":[1.5,2]}`},
		[]string{`{}`, `{"unit":"s"}`, `{"unit":"ms","samples":1}`})
	err := tool.Validate(schema, []byte(`{"unit":"ms","samples":[1.5,-2]}`))
	if !errors.Is(err, tool.ErrInvalidInput) || !strings.Contains(err.Error(), "$.samples[1]") {
		t.Errorf("Validate = %v, want ErrInvalidInput at $.samples[1]", err)
	}
}
