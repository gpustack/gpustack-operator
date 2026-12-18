package main

import (
	"context"
	"os"

	"github.com/spf13/cobra"

	"gpustack.ai/gpustack/cmd"
	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelmanager"
	"gpustack.ai/gpustack/pkg/modeltransfer"
	"gpustack.ai/gpustack/pkg/utils/signalx"
	"gpustack.ai/gpustack/pkg/worker"
	"gpustack.ai/gpustack/pkg/workergateway"
)

func main() {
	n := "gpustack-operator"
	c := &cobra.Command{
		Use:   n,
		Short: "manages GPUStack Kubernetes resources.",
	}
	c.AddCommand(worker.NewCommand())
	c.AddCommand(workergateway.NewCommand())
	c.AddCommand(devicemanager.NewCommand())
	c.AddCommand(modelforger.NewCommand())
	c.AddCommand(modelmanager.NewCommand())
	c.AddCommand(modeltransfer.NewCommand())
	c = cmd.Harness(c)

	// model-forger run-step owns PID 1 signal forwarding and child reaping via pkg/modelforger/step;
	// bypass signalx.Handler() so its background reaper and double-signal os.Exit(1) do not interfere.
	ctx := context.Background()
	if !isForgeRunStepCommand(c, os.Args[1:]) {
		ctx = signalx.Handler()
	}

	if err := c.ExecuteContext(ctx); err != nil {
		os.Exit(1)
	}
}

func isForgeRunStepCommand(root *cobra.Command, args []string) bool {
	target, _, err := root.Find(args)
	return err == nil && target != nil && target.Name() == "run-step" &&
		target.Parent() != nil && target.Parent().Name() == "model-forger"
}
