package bootstrap_test

import (
	"context"
	"fmt"
	"log/slog"

	"ocm.software/open-component-model/bindings/go/bootstrap"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/oci/compref"
)

func ExampleNew() {
	ctx := context.Background()

	inst, err := bootstrap.New(ctx,
		bootstrap.WithConfig(&genericv1.Config{}),
		bootstrap.WithBuiltinsOnly(true),
		bootstrap.WithLogger(slog.New(slog.DiscardHandler)),
		bootstrap.WithUserAgent("ocm-example/1.0"),
	)
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := inst.Close(ctx); err != nil {
			panic(err)
		}
	}()

	ref, err := compref.Parse("ghcr.io/example/repo//example.com/app:1.0.0")
	if err != nil {
		panic(err)
	}

	resolver, err := inst.ComponentVersionRepositoryResolver(ctx, ref)
	if err != nil {
		panic(err)
	}

	fmt.Println("ready:", inst.PluginManager() != nil && inst.Credentials() != nil && resolver != nil)
	// Output:
	// ready: true
}
