// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"azure.ai.content-understanding/internal/cuclient"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

const timingHelp = "Print CU service-call timing to stderr"

func timedCommand(cmd *cobra.Command) *cobra.Command {
	enabled := cmd.Flags().Bool("time", false, timingHelp)
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !*enabled {
			return run(cmd, args)
		}
		defer cmd.SetContext(cmd.Context())
		ctx, flush := collectCUTiming(cmd.Context(), cmd.ErrOrStderr(), true)
		cmd.SetContext(ctx)
		defer flush()
		return run(cmd, args)
	}
	return cmd
}

func collectCUTiming(ctx context.Context, writer io.Writer, enabled bool) (context.Context, func()) {
	if !enabled {
		return ctx, func() {}
	}
	var mu sync.Mutex
	var timings []cuclient.Timing
	ctx = cuclient.WithTiming(ctx, func(timing cuclient.Timing) {
		mu.Lock()
		defer mu.Unlock()
		timings = append(timings, timing)
	})
	return ctx, func() {
		mu.Lock()
		entries := timings
		timings = nil
		mu.Unlock()
		if len(entries) == 0 {
			return
		}
		slices.SortStableFunc(entries, func(a, b cuclient.Timing) int { return cmp.Compare(a.Input, b.Input) })
		var lines strings.Builder
		colorize := timingColor(writer)
		for _, timing := range entries {
			lines.WriteString(colorize(formatCUTiming(timing)))
			lines.WriteByte('\n')
		}
		if n, err := io.WriteString(writer, lines.String()); err != nil || n != lines.Len() {
			// Timing is diagnostic only; a write failure must not change the command's status.
			azdext.NewLogger("cu", azdext.LoggerOptions{Writer: writer}).Warn("Could not write CU timing to stderr.")
		}
	}
}

func formatCUTiming(timing cuclient.Timing) string {
	label := "CU timing: "
	if timing.Input > 0 {
		label += fmt.Sprintf("input %d: ", timing.Input)
	}
	if !timing.Polled {
		return fmt.Sprintf("%scall=%.2fs", label, timing.Call.Seconds())
	}
	return fmt.Sprintf("%s%s call=%.2fs polling=%.2fs total=%.2fs",
		label, timing.Operation, timing.Call.Seconds(), timing.Polling.Seconds(), (timing.Call + timing.Polling).Seconds())
}

func timingColor(writer io.Writer) func(string) string {
	stderr, _ := writer.(*os.File)
	_, noColor := os.LookupEnv("NO_COLOR")
	if !azdext.IsInteractiveTerminal(stderr) || noColor {
		return func(text string) string { return text }
	}
	// Use the spinner's bright blue, but let stderr, not stdout, determine color support.
	blue := color.New(color.FgHiBlue)
	blue.EnableColor()
	return func(text string) string { return blue.Sprint(text) }
}
