package managedherder

import (
	"context"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestServiceAcceptsCompilerPortableConfigForOwnerSelectedKagentClaudeContract(t *testing.T) {
	request := validRunRequest(materialize.ProviderClaude)
	request.Spec.Containers[0].Env[0].Value = string(validKagentClaudeConfig())

	controller := &recordingController{}
	service, err := NewServiceWithContract(materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1, controller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Run(context.Background(), request); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(controller.starts) != 1 || string(controller.starts[0].ConfigJSON) != string(validKagentClaudeConfig()) {
		t.Fatalf("kagent Claude activation = %#v", controller.starts)
	}
}

func TestServiceKagentClaudeContractRejectsClusterPrivateAuthority(t *testing.T) {
	service, err := NewServiceWithContract(materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1, &recordingController{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		raw  string
	}{
		{name: "executable", raw: strings.Replace(string(validKagentClaudeConfig()), `"root":`, `"claudeExecutable":"/tmp/claude","root":`, 1)},
		{name: "credential", raw: strings.Replace(string(validKagentClaudeConfig()), `"root":`, `"credential":"secret","root":`, 1)},
		{name: "resource", raw: strings.Replace(string(validKagentClaudeConfig()), `}}}`, `},"skills":[{"name":"review"}]}}`, 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := validRunRequest(materialize.ProviderClaude)
			request.Spec.Containers[0].Env[0].Value = test.raw
			if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("Run() code = %s, want InvalidArgument", status.Code(err))
			}
		})
	}

	if _, err := NewServiceWithContract(materialize.ProviderCodex, managedruntimecontract.KagentClaudeV1, &recordingController{}); err == nil {
		t.Fatal("NewServiceWithContract() accepted Codex for kagent Claude")
	}
}

func validKagentClaudeConfig() []byte {
	return []byte(`{"version":"v2","runtime":"claude","root":{"templateName":"agent-template","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`)
}
