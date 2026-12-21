package api

import (
	"context"

	"mvmctl/internal/service/jailer"
)

func verifyVMLaunchProjection(receipt jailer.VMLaunchResult) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := jailer.NewVMAPIBrokerClient().WaitReady(ctx, receipt)
		return err
	}
}
