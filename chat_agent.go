package einoai

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
)

type agentOptions struct {
	noOpenUI, noAsk, noConfirm bool
}

// AgentOption configures the built-in tools of NewChatModelAgent.
type AgentOption func(*agentOptions)

func WithoutOpenUI() AgentOption        { return func(o *agentOptions) { o.noOpenUI = true } }
func WithoutAskUser() AgentOption       { return func(o *agentOptions) { o.noAsk = true } }
func WithoutConfirmAction() AgentOption { return func(o *agentOptions) { o.noConfirm = true } }

// NewChatModelAgent adds presentation and human interaction tools to an Eino
// config. It never changes the caller's instruction or tool slice. To provide
// your own implementation of a reserved tool, disable the corresponding builtin.
func NewChatModelAgent[M adk.MessageType](ctx context.Context, config *adk.TypedChatModelAgentConfig[M], opts ...AgentOption) (*adk.TypedChatModelAgent[M], error) {
	if config == nil {
		return nil, errors.New("missing Eino agent config")
	}
	var options agentOptions
	for _, opt := range opts {
		opt(&options)
	}
	cfg := *config
	cfg.ToolsConfig.Tools = slices.Clone(config.ToolsConfig.Tools)
	for _, t := range cfg.ToolsConfig.Tools {
		if t == nil {
			return nil, errors.New("nil tool in Eino agent config")
		}
		info, err := t.Info(ctx)
		if err != nil {
			return nil, err
		}
		if info == nil {
			return nil, errors.New("missing tool info")
		}
		if (info.Name == "render_ui" && !options.noOpenUI) ||
			(info.Name == "ask_user" && !options.noAsk) ||
			(info.Name == "confirm_action" && !options.noConfirm) {
			return nil, fmt.Errorf("%q is already provided by einoai, remove the duplicate tool or disable the builtin", info.Name)
		}
	}
	for _, builtin := range []struct {
		disabled bool
		build    func() (tool.BaseTool, error)
	}{
		{options.noAsk, AskUserTool},
		{options.noConfirm, ConfirmActionTool},
		{options.noOpenUI, OpenUITool[M]},
	} {
		if builtin.disabled {
			continue
		}
		t, err := builtin.build()
		if err != nil {
			return nil, err
		}
		cfg.ToolsConfig.Tools = append(cfg.ToolsConfig.Tools, t)
	}
	if !options.noOpenUI {
		cfg.Instruction += "\n\n" + openUIInstruction
	}
	return adk.NewTypedChatModelAgent(ctx, &cfg)
}
