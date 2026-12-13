package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every code audit.go declares has en and zh client text.
//
//	go test ./internal/server/messages -run TestAuditCodesHaveClientText
func TestAuditCodesHaveClientText(t *testing.T) {
	source, err := os.ReadFile("audit.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := regexp.MustCompile(`= "([A-Z][A-Z_]+)"`).FindAllSubmatch(source, -1)
	if len(declared) != 3 {
		t.Fatalf("audit.go declares %d codes, want 3", len(declared))
	}
	for _, locale := range []string{"en", "zh"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "common.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			APIError map[string]string `json:"apiError"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for _, m := range declared {
			if code := string(m[1]); strings.TrimSpace(doc.APIError[code]) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
		}
	}
}
