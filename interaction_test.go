package einoai_test

import (
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/xu756/einoai"
)

// Applications can install these tools without linking the Gin demo or its
// persistence layer. Business arguments must never become generic inputs.
func TestInteractionSchemas(t *testing.T) {
	for _, test := range []struct {
		name   string
		build  func() (tool.BaseTool, error)
		params []string
	}{
		{"ask_user", einoai.AskUserTool, []string{"question", "options", "allowOther"}},
		{"confirm_action", einoai.ConfirmActionTool, []string{"action", "target", "reason"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			instance, err := test.build()
			if err != nil {
				t.Fatal(err)
			}
			info, err := instance.Info(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if info.Name != test.name {
				t.Fatal(info.Name)
			}
			schema, err := info.ParamsOneOf.ToJSONSchema()
			if err != nil {
				t.Fatal(err)
			}
			if schema.Properties.Len() != len(test.params) {
				t.Fatalf("unexpected tool parameters: %v", schema.Properties)
			}
			for _, key := range test.params {
				if _, ok := schema.Properties.Get(key); !ok {
					t.Fatalf("missing %s", key)
				}
			}
		})
	}
}
