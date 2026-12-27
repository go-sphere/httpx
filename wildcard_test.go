package httpx

import (
	"os"
	"strings"
	"testing"
)

type mockRouterFeatureProvider struct {
	namedWildcard bool
}

func (m mockRouterFeatureProvider) SupportsRouterFeature(feature RouterFeature) bool {
	return feature == RouterFeatureNamedWildcard && m.namedWildcard
}

func TestFixWildcardPathIfNeed(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		supports  bool
		wantPath  string
		wantParam string
	}{
		{
			name:      "no wildcard path keeps original",
			path:      "/users/:id",
			supports:  false,
			wantPath:  "/users/:id",
			wantParam: "",
		},
		{
			name:      "named wildcard with support keeps original and returns name",
			path:      "/files/*filepath",
			supports:  true,
			wantPath:  "/files/*filepath",
			wantParam: "filepath",
		},
		{
			name:      "named wildcard without support converts to anonymous",
			path:      "/files/*filepath",
			supports:  false,
			wantPath:  "/files/*",
			wantParam: "*",
		},
		{
			name:      "anonymous wildcard remains anonymous",
			path:      "/files/*",
			supports:  false,
			wantPath:  "/files/*",
			wantParam: "*",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPath, gotParam := FixWildcardPathIfNeed(
				mockRouterFeatureProvider{namedWildcard: tt.supports},
				tt.path,
			)

			if gotPath != tt.wantPath {
				t.Fatalf("path mismatch: got %q, want %q", gotPath, tt.wantPath)
			}
			if gotParam != tt.wantParam {
				t.Fatalf("param mismatch: got %q, want %q", gotParam, tt.wantParam)
			}
		})
	}
}

func TestToAnonymousWildcardPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty path", in: "", want: ""},
		{name: "no wildcard", in: "/health", want: "/health"},
		{name: "named wildcard", in: "/files/*filepath", want: "/files/*"},
		{name: "anonymous wildcard", in: "/files/*", want: "/files/*"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toAnonymousWildcardPath(tt.in)
			if got != tt.want {
				t.Fatalf("toAnonymousWildcardPath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestWildcardParamName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "no wildcard", in: "/users/:id", want: ""},
		{name: "named wildcard", in: "/files/*filepath", want: "filepath"},
		{name: "anonymous wildcard", in: "/files/*", want: "*"},
		// Only the first wildcard is extracted; multiple wildcard params are not
		// a shape routers support.
		{name: "multiple wildcards uses first one", in: "/a/*x/b/*y", want: "x"},
		{name: "wildcard in middle segment", in: "/a/*name/detail", want: "name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WildcardParamName(tt.in)
			if got != tt.want {
				t.Fatalf("WildcardParamName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestFixWildcardPathIfNeedNilProvider(t *testing.T) {
	fixed, param := FixWildcardPathIfNeed(nil, "/files/*path")
	if fixed != "/files/*" || param != "*" {
		t.Fatalf("FixWildcardPathIfNeed(nil, ...) = (%q, %q), want (%q, %q)", fixed, param, "/files/*", "*")
	}
}

// grammarCategoryMessage maps a fixture violation category to the fragment
// ValidateWildcardPath puts in its error.
var grammarCategoryMessage = map[string]string{
	"not-segment-start": "must start its own path segment",
	"not-final":         "must be the final path segment",
	"multiple":          "only one wildcard",
	"anonymous":         "must be named",
}

type grammarCase struct {
	valid    bool
	category string
	path     string
}

// loadGrammarCases parses testdata/route_grammar.golden.
func loadGrammarCases(t *testing.T) []grammarCase {
	t.Helper()
	data, err := os.ReadFile("testdata/route_grammar.golden")
	if err != nil {
		t.Fatal(err)
	}
	var cases []grammarCase
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 || (fields[0] != "valid" && fields[0] != "invalid") {
			t.Fatalf("malformed fixture line %q", line)
		}
		cases = append(cases, grammarCase{valid: fields[0] == "valid", category: fields[1], path: fields[2]})
	}
	if len(cases) == 0 {
		t.Fatal("route grammar fixture is empty")
	}
	return cases
}

func TestValidateWildcardPathGrammarFixture(t *testing.T) {
	for _, c := range loadGrammarCases(t) {
		t.Run(c.path, func(t *testing.T) {
			err := ValidateWildcardPath(c.path)
			if c.valid {
				if c.category != "ok" {
					t.Fatalf("valid case must use category ok, got %q", c.category)
				}
				if err != nil {
					t.Fatalf("ValidateWildcardPath(%q) = %v, want nil", c.path, err)
				}
				return
			}
			want, known := grammarCategoryMessage[c.category]
			if !known {
				t.Fatalf("unknown violation category %q", c.category)
			}
			if err == nil {
				t.Fatalf("ValidateWildcardPath(%q) = nil, want %s violation", c.path, c.category)
			}
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("ValidateWildcardPath(%q) = %q, want %s violation (%q)", c.path, err, c.category, want)
			}
		})
	}
}
