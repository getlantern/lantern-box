package main

import (
	"context"
	"fmt"

	box "github.com/sagernet/sing-box"
	"github.com/spf13/cobra"

	"github.com/getlantern/lantern-box/protocol/glamour"
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
)

var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "Check configuration",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := cmd.Flags().GetString("config")
		if err != nil {
			return fmt.Errorf("get config flag: %w", err)
		}
		if err := check(path); err != nil {
			return fmt.Errorf("configuration check failed: %w", err)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(checkCmd)
	checkCmd.Flags().String("config", "config.json", "Configuration file path")
}

func check(configPath string) error {
	boxCtx, options, err := readConfig(configPath)
	if err != nil {
		return err
	}
	// A bad glamour spec only disables its outbound when a box starts, and
	// glamour inbounds that conflict fail only at Start, so box.New below
	// accepts both; a check refuses them. The same goes for a hysteria2x
	// outbound's shaping.
	if err := glamour.CheckOptions(options); err != nil {
		return err
	}
	if err := hysteria2x.CheckOptions(options); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(boxCtx)
	instance, err := box.New(box.Options{
		Context: ctx,
		Options: options,
	})
	if err == nil {
		// A glamour inbound's detour is checked at Start, which a check
		// doesn't run.
		err = glamour.CheckDetours(instance.Inbound())
		instance.Close()
	}
	cancel()
	return err
}
