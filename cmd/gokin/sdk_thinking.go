package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func resolveSDKLaunchThinking(cmd *cobra.Command, sdkRuntime bool) (*int32, error) {
	if cmd == nil {
		return nil, nil
	}
	flags := cmd.Flags()
	modeSet := flags.Changed("thinking")
	budgetSet := flags.Changed("max-thinking-tokens")
	displaySet := flags.Changed("thinking-display")
	if (modeSet || budgetSet || displaySet) && !sdkRuntime {
		return nil, fmt.Errorf("thinking options require SDK stream-json input and output")
	}
	if displaySet && sdkThinkingDisplay != "omitted" {
		return nil, fmt.Errorf("thinking display %q is unavailable on this connection", sdkThinkingDisplay)
	}
	if budgetSet {
		if modeSet {
			return nil, fmt.Errorf("--max-thinking-tokens and --thinking cannot be combined")
		}
		if sdkThinkingTokens < 0 {
			return nil, fmt.Errorf("--max-thinking-tokens must be nonnegative")
		}
		budget := sdkThinkingTokens
		return &budget, nil
	}
	if modeSet {
		switch sdkThinkingMode {
		case "adaptive":
			return nil, nil
		case "disabled":
			budget := int32(0)
			return &budget, nil
		default:
			return nil, fmt.Errorf("--thinking requires adaptive or disabled")
		}
	}
	return nil, nil
}
