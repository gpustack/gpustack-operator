package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gpustack.ai/gpustack/pkg/sshserver"
)

var (
	version   = "dev"
	gitCommit = "HEAD"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "--version", "-version", "version":
		_, _ = fmt.Fprintf(stdout, "gpustack-sshd %s (%s)\n", version, gitCommit)
		return 0
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "stage":
		return runStage(args[1:], stderr)
	case "serve":
		return runServe(args[1:], stderr)
	case "capdrop":
		return runCapdrop(args[1:], stderr)
	case "sftp-serve":
		return runSFTPServe(args[1:], stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd: unknown subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: gpustack-sshd <stage|serve|capdrop|sftp-serve|version> [flags]")
}

func runStage(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("gpustack-sshd stage", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var dest string
	fs.StringVar(&dest, "dest", sshserver.DefaultStageDir, "Destination directory for staged binary and host key.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd stage: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	if err := sshserver.Stage(sshserver.StageOptions{DestDir: dest}); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd stage: %v\n", err)
		return 1
	}
	return 0
}

func runServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("gpustack-sshd serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		daemonize      bool
		listen         string
		hostKey        string
		authorizedKeys string
		workspace      string
		keepCaps       string
		privileged     bool
		selfBin        string
	)
	fs.BoolVar(&daemonize, "daemonize", false, "Detach into background and exit after listener is bound.")
	fs.StringVar(&listen, "listen", sshserver.DefaultListenAddr, "TCP listen address.")
	fs.StringVar(&hostKey, "host-key", filepath.Join(sshserver.DefaultStageDir, sshserver.StagedHostKeyName), "Path to SSH host private key.")
	fs.StringVar(&authorizedKeys, "authorized-keys", sshserver.DefaultAuthorizedKeysPath, "Path to authorized_keys file.")
	fs.StringVar(&workspace, "workspace", sshserver.DefaultWorkspace, "Default workspace directory for sessions.")
	fs.StringVar(&keepCaps, "keep-caps", "", "Comma-separated Linux capability names to keep in sessions.")
	fs.BoolVar(&privileged, "privileged", false, "Skip capability dropping for user sessions.")
	fs.StringVar(&selfBin, "self-bin", "", "Override executable path used for daemonize and capdrop re-exec.")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	if _, err := sshserver.ParseCapabilities(keepCaps); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd serve: invalid --keep-caps: %v\n", err)
		return 1
	}

	if daemonize {
		childArgs := []string{
			"serve",
			"--listen", listen,
			"--host-key", hostKey,
			"--authorized-keys", authorizedKeys,
			"--workspace", workspace,
		}
		if keepCaps != "" {
			childArgs = append(childArgs, "--keep-caps", keepCaps)
		}
		if privileged {
			childArgs = append(childArgs, "--privileged")
		}
		if selfBin != "" {
			childArgs = append(childArgs, "--self-bin", selfBin)
		}
		if _, err := sshserver.Daemonize(sshserver.DaemonizeOptions{
			SelfBin: selfBin,
			Args:    childArgs,
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "gpustack-sshd serve: %v\n", err)
			return 1
		}
		return 0
	}

	ready := sshserver.OpenReadyNotifierFromEnv()
	srv, err := sshserver.NewServer(sshserver.Config{
		ListenAddr:         listen,
		HostKeyPath:        hostKey,
		AuthorizedKeysPath: authorizedKeys,
		Workspace:          workspace,
		KeepCaps:           keepCaps,
		Privileged:         privileged,
		EnableSubreaper:    true,
		SelfBin:            selfBin,
		LogWriter:          stderr,
	})
	if err != nil {
		ready.NotifyErr(err)
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd serve: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := srv.ListenAndServe(ctx, ready); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd serve: %v\n", err)
		return 1
	}
	return 0
}

func runCapdrop(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("gpustack-sshd capdrop", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var keepCaps string
	fs.StringVar(&keepCaps, "keep-caps", "", "Comma-separated Linux capability names to keep.")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 || strings.TrimSpace(cmdArgs[0]) == "" {
		_, _ = fmt.Fprintln(stderr, "gpustack-sshd capdrop: missing program after '--'")
		return 2
	}

	if err := sshserver.CapDropAndExec(keepCaps, cmdArgs[0], cmdArgs[1:]); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd capdrop: %v\n", err)
		return 1
	}
	return 0
}

func runSFTPServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("gpustack-sshd sftp-serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var workspace string
	fs.StringVar(&workspace, "workspace", sshserver.DefaultWorkspace, "Working directory for SFTP requests.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd sftp-serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	if err := sshserver.ServeSFTPStdio(workspace, os.Stdin, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "gpustack-sshd sftp-serve: %v\n", err)
		return 1
	}
	return 0
}
