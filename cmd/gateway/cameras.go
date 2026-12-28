package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"conduit/internal/camera"
)

// CamerasRootCmd is `conduit cameras`.
func CamerasRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cameras",
		Short: "UniFi Protect cameras",
	}
	cmd.AddCommand(camerasProbeCmd(agentShellReason))
	return cmd
}

func camerasProbeCmd(agentShell func() string) *cobra.Command {
	var save string
	var pause time.Duration
	cmd := &cobra.Command{
		Use:   "probe",
		Short: "Measure what the console gives for recorded video",
		Long: `Measure what the UniFi console gives for recorded video.

Recorded video is not in the console's official API. This signs in to the
unofficial one as a local, view-only user (cameras.username and
cameras.password in the config, the password as a ${VAR} reference) and
asks for the events of the last 24 hours, 5 stills from the past, 3
exports of 10 seconds, and for playback one more export that follows the
first, one in a smaller size, a time-lapse and the picture of a detection:
at most 18 requests, one at a time. For each it prints the
status, the time to the first byte and in all, the size, and what the file
says about its codec, resolution, length and start.

It only reads. The report numbers the cameras, in the order Aegis lists
them, and holds no name, address or token. A refused sign-in is not tried
again. Nothing is written to disk without --save.

It is the owner's command: it is refused from the agent's shell.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if why := agentShell(); why != "" {
				return fmt.Errorf("refusing to sign in to the camera console from inside the gateway's own tools (%s); run it yourself in a terminal", why)
			}
			if pause < time.Second {
				return errors.New("--pause must be at least 1s")
			}
			cfg, err := loadExistingConfig(cfgFile)
			if err != nil {
				return err
			}
			if save != "" {
				if err := os.MkdirAll(save, 0o700); err != nil {
					return err
				}
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			c := cfg.Cameras
			return camera.Probe(ctx, camera.ProbeOptions{
				URL: c.URL, Username: c.Username, Password: c.Password,
				InsecureTLS: c.InsecureTLS, CAFile: c.CAFile,
				Pause: pause, Save: save, Out: cmd.OutOrStdout(),
			})
		},
	}
	cmd.Flags().StringVar(&save, "save", "", "also write the stills and clips to this folder, to compare the clock in the picture with the time asked for")
	cmd.Flags().DurationVar(&pause, "pause", 2*time.Second, "wait this long between two requests")
	return cmd
}
