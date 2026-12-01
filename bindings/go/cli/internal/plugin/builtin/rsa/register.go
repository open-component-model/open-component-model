package rsa

import (
	"errors"
	"fmt"

	filesystemv1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1/spec"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/credentialtyperepository"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/signinghandler"
	"ocm.software/open-component-model/bindings/go/rsa/signing/handler"
	rsasigningv1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func Register(
	signingHandlerRegistry *signinghandler.SigningRegistry,
	credentialTypeRegistry *credentialtyperepository.CredentialTypeRegistry,
	// TODO add filesystem and logging awareness to rsa handler
	_ *filesystemv1.Config,
) error {
	scheme := runtime.NewScheme()
	if err := scheme.RegisterScheme(rsasigningv1.Scheme); err != nil {
		return err
	}

	hdlr, err := handler.New(scheme, true)
	if err != nil {
		return err
	}

	if err := credentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(hdlr); err != nil {
		return fmt.Errorf("could not register RSA credential types: %w", err)
	}

	return errors.Join(
		signingHandlerRegistry.RegisterInternalComponentSignatureHandler(hdlr),
	)
}
