package main

import (
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"log/slog"
	"os"

	plugin "ocm.software/open-component-model/bindings/go/plugin/client/sdk"
	credentialpluginv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/credentialplugin/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager/endpoints"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/credentialplugin"
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// EchoCredential is a minimal credential type handled by the test plugin.
type EchoCredential struct {
	Type     runtime.Type `json:"type"`
	Instance string       `json:"instance,omitempty"`
}

func (e *EchoCredential) GetType() runtime.Type    { return e.Type }
func (e *EchoCredential) SetType(typ runtime.Type) { e.Type = typ }
func (e *EchoCredential) DeepCopyTyped() runtime.Typed {
	cp := *e
	return &cp
}

var echoCredentialType = runtime.NewVersionedType("EchoCredentialPlugin", "v1")

type echoPlugin struct{}

var _ credentialpluginv1.CredentialPluginContract[*EchoCredential] = (*echoPlugin)(nil)

func (*echoPlugin) Ping(context.Context) error { return nil }

func (*echoPlugin) GetConsumerIdentity(_ context.Context, req credentialpluginv1.GetConsumerIdentityRequest[*EchoCredential]) (runtime.Identity, error) {
	id := runtime.Identity{
		"instance": req.Credential.Instance,
	}
	id.SetType(echoCredentialType)
	return id, nil
}

func (*echoPlugin) Resolve(_ context.Context, req credentialpluginv1.ResolveRequest[*EchoCredential], _ runtime.Typed) (runtime.Typed, error) {
	payload := map[string]any{
		"type":       "Credentials/v1",
		"properties": map[string]string(req.Identity),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal resolved payload: %w", err)
	}
	return &runtime.Raw{
		Type: runtime.NewVersionedType("Credentials", "v1"),
		Data: data,
	}, nil
}

func main() {
	args := os.Args[1:]
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	scheme := runtime.NewScheme()
	scheme.MustRegisterWithAlias(&EchoCredential{}, echoCredentialType)
	capabilities := endpoints.NewEndpoints(scheme)

	if err := credentialplugin.RegisterCredentialPlugin(&EchoCredential{}, &echoPlugin{}, capabilities); err != nil {
		logger.Error("failed to register credential plugin", "error", err)
		os.Exit(1)
	}

	if len(args) > 0 && args[0] == "capabilities" {
		content, err := json.Marshal(capabilities, runtime.JSONOptions)
		if err != nil {
			logger.Error("failed to marshal capabilities", "error", err)
			os.Exit(1)
		}
		if _, err := fmt.Fprintln(os.Stdout, string(content)); err != nil {
			logger.Error("failed to print capabilities", "error", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	configData := flag.String("config", "", "Plugin config.")
	flag.Parse()
	if configData == nil || *configData == "" {
		logger.Error("missing required flag --config")
		os.Exit(1)
	}

	conf := types.Config{}
	if err := json.Unmarshal([]byte(*configData), &conf); err != nil {
		logger.Error("failed to unmarshal config", "error", err)
		os.Exit(1)
	}
	if conf.ID == "" {
		logger.Error("plugin config has no ID")
		os.Exit(1)
	}

	ocmPlugin := plugin.NewPlugin(context.Background(), logger, conf, os.Stdout)
	if err := ocmPlugin.RegisterHandlers(capabilities.GetHandlers()...); err != nil {
		logger.Error("failed to register handlers", "error", err)
		os.Exit(1)
	}
	if err := ocmPlugin.Start(context.Background()); err != nil {
		logger.Error("failed to start plugin", "error", err)
		os.Exit(1)
	}
}
