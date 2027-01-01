package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"sshell/internal/control"
	"sshell/internal/daemon"
)

// version is overridden at release time with -ldflags "-X main.version=...".
var version = "0.1.0"

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshell:", err)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	if len(args) == 0 {
		printUsage(os.Stderr)
		return 2, errors.New("a command is required")
	}

	statePath, err := configuredStatePath()
	if err != nil {
		return 1, err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	switch args[0] {
	case "connect":
		return connectCommand(ctx, statePath, args[1:])
	case "exec":
		return execCommand(ctx, statePath, args[1:])
	case "jobs":
		return jobsCommand(ctx, statePath, args[1:])
	case "attach":
		return attachCommand(ctx, statePath, args[1:])
	case "cancel":
		return cancelCommand(ctx, statePath, args[1:])
	case "cp":
		return copyCommand(ctx, statePath, args[1:])
	case "list", "status":
		return listCommand(ctx, statePath, args[1:])
	case "disconnect":
		return disconnectCommand(ctx, statePath, args[1:])
	case "stop":
		return stopCommand(ctx, statePath, args[1:])
	case "daemon":
		return daemonCommand(statePath, args[1:])
	case "version", "--version", "-v":
		fmt.Println(version)
		return 0, nil
	case "help", "--help", "-h":
		printUsage(os.Stdout)
		return 0, nil
	default:
		printUsage(os.Stderr)
		return 2, fmt.Errorf("unknown command %q", args[0])
	}
}

func connectCommand(ctx context.Context, statePath string, args []string) (int, error) {
	flags := flag.NewFlagSet("connect", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var req control.ConnectRequest
	var askPassword, askPassphrase, acceptNew bool
	flags.StringVar(&req.User, "user", "", "SSH user")
	flags.StringVar(&req.Identity, "identity", "", "private key path")
	flags.StringVar(&req.Identity, "i", "", "private key path")
	flags.StringVar(&req.KnownHosts, "known-hosts", "", "known_hosts path")
	flags.BoolVar(&req.Insecure, "insecure", false, "skip host key verification")
	flags.BoolVar(&acceptNew, "accept-new", false, "auto-accept an unknown host key on first connect")
	flags.BoolVar(&req.NoSave, "no-save", false, "do not save connection profile")
	flags.BoolVar(&req.SavePassword, "save-password", false, "store password in the OS keyring for auto-reconnect")
	flags.Var(&passwordFlag{target: &req.Password, interactive: &askPassword}, "password", "SSH password, or empty to prompt securely")
	flags.BoolVar(&askPassphrase, "ask-passphrase", false, "prompt for key passphrase")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() != 2 {
		return 2, errors.New("usage: sshell connect [options] NAME [USER@]HOST[:PORT]")
	}
	req.Name = flags.Arg(0)
	req.Target = flags.Arg(1)
	if req.SavePassword {
		switch {
		case req.NoSave:
			return 2, errors.New("--save-password and --no-save cannot be combined")
		case req.Identity != "":
			return 2, errors.New("--save-password cannot be combined with --identity")
		}
		if req.Password == "" && !askPassword {
			askPassword = true
		}
	}
	if acceptNew && req.Insecure {
		return 2, errors.New("--accept-new cannot be combined with --insecure")
	}

	var err error
	req.Identity, err = normalizeClientPath(req.Identity)
	if err != nil {
		return 2, fmt.Errorf("resolve identity path: %w", err)
	}
	req.KnownHosts, err = normalizeClientPath(req.KnownHosts)
	if err != nil {
		return 2, fmt.Errorf("resolve known_hosts path: %w", err)
	}
	if askPassword {
		req.Password, err = promptSecret("SSH password: ")
		if err != nil {
			return 1, err
		}
	}
	if askPassphrase {
		req.Passphrase, err = promptSecret("Key passphrase: ")
		if err != nil {
			return 1, err
		}
	}

	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	response, err := client.Connect(ctx, req)
	if err != nil {
		var hostKeyErr *control.HostKeyIssueError
		if errors.As(err, &hostKeyErr) {
			return handleHostKeyIssue(ctx, client, req, *hostKeyErr, acceptNew)
		}
		return 1, err
	}
	printConnected(req.Name, req.Target, response.Persisted, req.SavePassword)
	return 0, nil
}

// printConnected reports the outcome of a successful connect. Both the direct
// path and the first-trust retry path use it so --save-password is always
// reported as "(saved password)".
func printConnected(name, target string, persisted, savedPassword bool) {
	if !persisted {
		fmt.Printf("connected %s -> %s (not saved)\n", name, target)
		return
	}
	suffix := "saved"
	if savedPassword {
		suffix = "saved password"
	}
	fmt.Printf("connected %s -> %s (%s)\n", name, target, suffix)
}

// handleHostKeyIssue implements the CLI side of first-connection host-key
// trust. The daemon cannot prompt (it has no terminal), so this command
// process owns all policy: --accept-new auto-accepts an unknown host, an
// interactive terminal prompts OpenSSH-style, and everything else fails with
// clear remediation hints. A mismatched or revoked key is always refused.
func handleHostKeyIssue(
	ctx context.Context,
	client *control.Client,
	req control.ConnectRequest,
	hostKeyErr control.HostKeyIssueError,
	acceptNew bool,
) (int, error) {
	issue := hostKeyErr.Issue
	switch issue.Status {
	case control.HostKeyMismatch:
		return 1, errors.New(
			"REMOTE HOST IDENTIFICATION HAS CHANGED for " + issue.Host +
				"\nThe host key no longer matches the one in " + issue.KnownHosts +
				".\nPossible man-in-the-middle attack; the connection was refused.\n" +
				"Remove the stale entry with: ssh-keygen -R '" + issue.Host + "'",
		)
	case control.HostKeyRevoked:
		return 1, errors.New(
			"host key for " + issue.Host + " is revoked in " + issue.KnownHosts +
				"; the connection was refused",
		)
	}

	fmt.Fprintf(os.Stderr, "The authenticity of host '%s' can't be established.\n", issue.Host)
	fmt.Fprintf(os.Stderr, "%s key fingerprint is %s.\n", hostKeyLabel(issue.KeyType), issue.Fingerprint)

	if !acceptNew && !term.IsTerminal(int(os.Stdin.Fd())) {
		return 1, errors.New(
			"host key verification failed: " + issue.Host + " is not in " + issue.KnownHosts +
				"\nAdd it non-interactively with:\n    ssh-keyscan -p " + portOf(issue.Host) + " " + hostOf(issue.Host) +
				" >> " + issue.KnownHosts + "\nor retry with --accept-new to accept this host key once; " +
				"use --insecure only for trusted test systems",
		)
	}

	if !acceptNew {
		accepted, promptErr := confirmHostKey(issue, readLine)
		if promptErr != nil {
			return 1, promptErr
		}
		if !accepted {
			return 1, errors.New("host key verification failed")
		}
	}

	if err := control.AppendKnownHost(issue.KnownHosts, issue.Host, issue.Key); err != nil {
		return 1, fmt.Errorf("record host key: %w", err)
	}

	// The known_hosts file is re-read on every dial, so the recorded key is
	// now authoritative: retry the connect once and report its real result.
	response, err := client.Connect(ctx, req)
	if err != nil {
		return 1, err
	}
	printConnected(req.Name, req.Target, response.Persisted, req.SavePassword)
	return 0, nil
}

// confirmHostKey prompts for first-trust exactly like OpenSSH: accept "yes"
// or the printed fingerprint (with or without the SHA256: prefix); anything
// else refuses. The readLine argument is injectable for tests.
func confirmHostKey(issue control.HostKeyIssue, readLine func() (string, error)) (bool, error) {
	fmt.Fprintf(os.Stderr, "Are you sure you want to continue connecting (yes/no/[fingerprint])? ")
	answer, err := readLine()
	if err != nil {
		return false, fmt.Errorf("read confirmation: %w", err)
	}
	answer = strings.TrimSpace(answer)
	if answer == "yes" {
		return true, nil
	}
	if answer == issue.Fingerprint || strings.TrimPrefix(answer, "SHA256:") == strings.TrimPrefix(issue.Fingerprint, "SHA256:") {
		return true, nil
	}
	return false, nil
}

func readLine() (string, error) {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return line, err
}

func hostKeyLabel(keyType string) string {
	switch keyType {
	case ssh.KeyAlgoED25519:
		return "ED25519"
	case ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		return "ECDSA"
	case ssh.KeyAlgoRSA:
		return "RSA"
	default:
		return strings.ToUpper(keyType)
	}
}

func hostOf(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

func portOf(address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "22"
	}
	return port
}

// passwordFlag accepts an optional value: "sshell connect --password" prompts
// interactively (legacy behavior), while "--password=secret" uses the value as
// the SSH password without prompting. The interactive flag is set to true only
// when the option appears without a value.
type passwordFlag struct {
	target      *string
	interactive *bool
}

func (f *passwordFlag) String() string { return *f.target }
func (f *passwordFlag) Set(value string) error {
	*f.interactive = value == ""
	*f.target = value
	return nil
}

func execCommand(ctx context.Context, statePath string, args []string) (int, error) {
	flags := flag.NewFlagSet("exec", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	timeout := flags.Duration("timeout", 0, "remote command timeout")
	detach := flags.Bool("detach", false, "run as a background job")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() < 2 {
		return 2, errors.New("usage: sshell exec [--timeout DURATION] [--detach] NAME COMMAND...")
	}
	if *timeout < 0 || *timeout > 24*time.Hour {
		return 2, errors.New("timeout must be between 0 and 24h")
	}

	seconds := durationSeconds(*timeout)
	req := control.ExecRequest{
		Name: flags.Arg(0), Command: strings.Join(flags.Args()[1:], " "), TimeoutSeconds: seconds,
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	if *detach {
		response, err := client.StartJob(ctx, req)
		if err != nil {
			return 1, err
		}
		fmt.Printf("started job %s\n", response.Job.ID)
		return 0, nil
	}
	exitCode, err := client.ExecStream(ctx, req, os.Stdout, os.Stderr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// The user interrupted the command; report it like a shell would
			// instead of surfacing the stream-read error.
			return 130, nil
		}
		var timeoutError *control.CommandTimeoutError
		if errors.As(err, &timeoutError) {
			return 124, err
		}
		return 1, err
	}
	if exitCode < 0 || exitCode > 255 {
		exitCode = 1
	}
	return exitCode, nil
}

func jobsCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: sshell jobs")
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	response, err := client.Jobs(ctx)
	if err != nil {
		return 1, err
	}

	table := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tCONNECTION\tSTATUS\tSTARTED\tOUTPUT\tCOMMAND")
	for _, job := range response.Jobs {
		output := fmt.Sprintf("%d B", job.OutputBytes)
		if job.OutputTruncated {
			output += "+"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
			job.ID, job.ConnectionName, formatJobStatus(job), formatTime(job.StartedAt),
			output, formatJobCommand(job.Command))
	}
	_ = table.Flush()
	return 0, nil
}

func attachCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: sshell attach JOB_ID")
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	exitCode, err := client.AttachJob(ctx, args[0], os.Stdout, os.Stderr)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// Interrupting attach only stops this view; the job keeps running.
			return 0, nil
		}
		var timeoutError *control.CommandTimeoutError
		if errors.As(err, &timeoutError) {
			return 124, err
		}
		var canceledError *control.JobCanceledError
		if errors.As(err, &canceledError) {
			return 130, err
		}
		return 1, err
	}
	if exitCode < 0 || exitCode > 255 {
		exitCode = 1
	}
	return exitCode, nil
}

func cancelCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: sshell cancel JOB_ID")
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	job, err := client.CancelJob(ctx, args[0])
	if err != nil {
		return 1, err
	}
	if job.Status == control.JobRunning {
		fmt.Printf("cancellation requested for job %s\n", job.ID)
	} else {
		fmt.Printf("job %s is already %s\n", job.ID, job.Status)
	}
	return 0, nil
}

type copyEndpoint struct {
	connection string
	path       string
	remote     bool
}

func copyCommand(ctx context.Context, statePath string, args []string) (int, error) {
	flags := flag.NewFlagSet("cp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	timeout := flags.Duration("timeout", 0, "file transfer timeout")
	force := flags.Bool("force", false, "overwrite the destination")
	resume := flags.Bool("resume", false, "resume an interrupted single-file transfer")
	var recursive bool
	var excludes stringListFlag
	links := flags.String("links", "skip", "symbolic link strategy: skip or preserve")
	flags.BoolVar(&recursive, "recursive", false, "copy a directory recursively")
	flags.BoolVar(&recursive, "r", false, "copy a directory recursively")
	flags.Var(&excludes, "exclude", "exclude a relative path pattern (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() != 2 {
		return 2, errors.New("usage: sshell cp [--timeout DURATION] [--force] SOURCE DESTINATION")
	}
	if *timeout < 0 || *timeout > 24*time.Hour {
		return 2, errors.New("timeout must be between 0 and 24h")
	}
	source, err := parseCopyEndpoint(flags.Arg(0))
	if err != nil {
		return 2, err
	}
	destination, err := parseCopyEndpoint(flags.Arg(1))
	if err != nil {
		return 2, err
	}
	if source.remote == destination.remote {
		return 2, errors.New("exactly one copy endpoint must use NAME:REMOTE_PATH")
	}
	if err := validateRecursiveOptions(recursive, *links, excludes); err != nil {
		return 2, err
	}
	if recursive && *resume {
		return 2, errors.New("--resume currently supports single-file transfers only")
	}

	transferCtx := ctx
	cancel := func() {}
	if *timeout > 0 {
		transferCtx, cancel = context.WithTimeout(ctx, *timeout)
	}
	defer cancel()
	client, err := daemon.EnsureClient(transferCtx, statePath)
	if err != nil {
		return transferErrorResult(err)
	}
	seconds := durationSeconds(*timeout)
	if recursive {
		if source.remote {
			return downloadTreeCommand(
				transferCtx, client, source, destination.path, seconds, *force,
				excludes, *links,
			)
		}
		return uploadTreeCommand(
			transferCtx, client, source.path, destination, seconds, *force,
			excludes, *links,
		)
	}
	if source.remote {
		return downloadCommand(
			transferCtx, client, source, destination.path, seconds, *force, *resume,
		)
	}
	return uploadCommand(
		transferCtx, client, source.path, destination, seconds, *force, *resume,
	)
}

func uploadCommand(
	ctx context.Context,
	client *control.Client,
	localPath string,
	destination copyEndpoint,
	timeoutSeconds int,
	force bool,
	resume bool,
) (int, error) {
	localPath, err := filepath.Abs(localPath)
	if err != nil {
		return 1, fmt.Errorf("resolve local source: %w", err)
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return 1, fmt.Errorf("inspect local source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 1, fmt.Errorf("local source %q is not a regular file", localPath)
	}
	request := control.UploadRequest{
		Name: destination.connection, RemotePath: destination.path,
		SourceName: filepath.Base(localPath), Size: info.Size(),
		Overwrite: force, TimeoutSeconds: timeoutSeconds,
	}
	if resume {
		request.Resume = true
		request.SourceID = localResumeSourceID(info, request.SourceName)
	}
	upload := func() (control.TransferResponse, int64, error) {
		var resumeOffset int64
		if request.Resume {
			status, err := client.PrepareUpload(ctx, request)
			if err != nil {
				return control.TransferResponse{}, 0, err
			}
			if status.Offset < 0 || status.Offset > request.Size {
				return control.TransferResponse{}, 0, fmt.Errorf(
					"daemon returned invalid resume offset %d", status.Offset,
				)
			}
			resumeOffset = status.Offset
			request.ResumeOffset = resumeOffset
		}
		file, err := os.Open(localPath)
		if err != nil {
			return control.TransferResponse{}, resumeOffset, fmt.Errorf("open local source: %w", err)
		}
		defer file.Close()
		currentInfo, err := file.Stat()
		if err != nil {
			return control.TransferResponse{}, resumeOffset, fmt.Errorf("reinspect local source: %w", err)
		}
		if currentInfo.Size() != request.Size || request.Resume &&
			localResumeSourceID(currentInfo, request.SourceName) != request.SourceID {
			return control.TransferResponse{}, resumeOffset, errors.New("local source changed before upload")
		}
		if resumeOffset > 0 {
			if offset, err := file.Seek(resumeOffset, io.SeekStart); err != nil {
				return control.TransferResponse{}, resumeOffset, fmt.Errorf("seek local source: %w", err)
			} else if offset != resumeOffset {
				return control.TransferResponse{}, resumeOffset, fmt.Errorf(
					"seek local source returned offset %d, expected %d", offset, resumeOffset,
				)
			}
		}
		progress := newTransferProgress("upload", info.Size())
		progress.resumeFrom(resumeOffset)
		progress.start()
		response, err := client.UploadFile(ctx, request, file, progress.update)
		progress.finish(err == nil)
		return response, resumeOffset, err
	}

	response, resumedFrom, err := upload()
	var existsError *control.DestinationExistsError
	if errors.As(err, &existsError) && !request.Overwrite {
		confirmed, confirmErr := confirmOverwrite(
			fmt.Sprintf("%s:%s", destination.connection, destination.path),
		)
		if confirmErr != nil {
			return 1, confirmErr
		}
		if !confirmed {
			fmt.Println("copy canceled")
			return 0, nil
		}
		request.Overwrite = true
		response, resumedFrom, err = upload()
	}
	if err != nil {
		if resume {
			err = retainedResumeError(err)
		}
		return transferErrorResult(err)
	}
	details := formatByteCount(response.Bytes)
	if resumedFrom > 0 {
		details += fmt.Sprintf(", resumed from %s", formatByteCount(resumedFrom))
	}
	fmt.Printf(
		"uploaded %s -> %s:%s (%s)\n",
		localPath, destination.connection, response.Path, details,
	)
	return 0, nil
}

func downloadCommand(
	ctx context.Context,
	client *control.Client,
	source copyEndpoint,
	localPath string,
	timeoutSeconds int,
	force bool,
	resume bool,
) (int, error) {
	localPath, err := resolveDownloadPath(localPath, source.path)
	if err != nil {
		return 1, err
	}
	overwrite := force
	if _, err := os.Stat(localPath); err == nil {
		if !overwrite {
			confirmed, confirmErr := confirmOverwrite(localPath)
			if confirmErr != nil {
				return 1, confirmErr
			}
			if !confirmed {
				fmt.Println("copy canceled")
				return 0, nil
			}
			overwrite = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 1, fmt.Errorf("inspect local destination: %w", err)
	}
	if resume {
		return downloadResumableCommand(
			ctx, client, source, localPath, timeoutSeconds, overwrite,
		)
	}

	temp, err := os.CreateTemp(
		filepath.Dir(localPath), "."+filepath.Base(localPath)+".sshell-*.part",
	)
	if err != nil {
		return 1, fmt.Errorf("create local temporary file: %w", err)
	}
	tempPath := temp.Name()
	keepTemp := true
	defer func() {
		_ = temp.Close()
		if keepTemp {
			_ = os.Remove(tempPath)
		}
	}()

	progress := newTransferProgress("download", -1)
	progress.start()
	response, transferErr := client.DownloadFile(ctx, control.DownloadRequest{
		Name: source.connection, RemotePath: source.path, TimeoutSeconds: timeoutSeconds,
	}, temp, func(transferred, total int64) {
		progress.setTotal(total)
		progress.update(transferred, total)
	})
	progress.finish(transferErr == nil)
	if transferErr != nil {
		return transferErrorResult(transferErr)
	}
	if err := temp.Sync(); err != nil {
		return 1, fmt.Errorf("flush local temporary file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return 1, fmt.Errorf("close local temporary file: %w", err)
	}
	if err := installLocalFile(tempPath, localPath, overwrite); err != nil {
		return 1, err
	}
	keepTemp = false
	fmt.Printf(
		"downloaded %s:%s -> %s (%s)\n",
		source.connection, response.Path, localPath, formatByteCount(response.Bytes),
	)
	return 0, nil
}

func parseCopyEndpoint(value string) (copyEndpoint, error) {
	colon := strings.IndexByte(value, ':')
	if colon <= 0 || isWindowsDrivePath(value, colon) ||
		strings.ContainsAny(value[:colon], `/\\`) {
		return copyEndpoint{path: value}, nil
	}
	name := value[:colon]
	for _, char := range name {
		valid := char >= 'a' && char <= 'z' ||
			char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' ||
			char == '.' || char == '_' || char == '-'
		if !valid {
			return copyEndpoint{}, fmt.Errorf("invalid remote connection name %q", name)
		}
	}
	remotePath := value[colon+1:]
	if remotePath == "" {
		return copyEndpoint{}, errors.New("remote path cannot be empty")
	}
	return copyEndpoint{connection: name, path: remotePath, remote: true}, nil
}

func isWindowsDrivePath(value string, colon int) bool {
	if colon != 1 || len(value) < 3 {
		return false
	}
	drive := value[0]
	return (drive >= 'a' && drive <= 'z' || drive >= 'A' && drive <= 'Z') &&
		(value[2] == '/' || value[2] == '\\')
}

func resolveDownloadPath(localPath, remotePath string) (string, error) {
	if info, err := os.Stat(localPath); err == nil && info.IsDir() {
		name := path.Base(remotePath)
		if name == "." || name == "/" || name == "" {
			return "", errors.New("cannot derive a local file name from the remote path")
		}
		localPath = filepath.Join(localPath, name)
	}
	absolute, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("resolve local destination: %w", err)
	}
	return absolute, nil
}

func confirmOverwrite(destination string) (bool, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf(
			"destination %q already exists; use --force to overwrite", destination,
		)
	}
	fmt.Fprintf(os.Stderr, "overwrite %s? [y/N] ", destination)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read overwrite confirmation: %w", err)
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

func installLocalFile(tempPath, destination string, overwrite bool) error {
	if !overwrite {
		return installLocalFileWithoutOverwrite(tempPath, destination)
	}
	if err := os.Rename(tempPath, destination); err == nil {
		return nil
	}
	if err := os.Remove(destination); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace local destination: %w", err)
	}
	if err := os.Rename(tempPath, destination); err != nil {
		return fmt.Errorf("replace local destination: %w", err)
	}
	return nil
}

func installLocalFileWithoutOverwrite(tempPath, destination string) error {
	if err := os.Link(tempPath, destination); err == nil {
		if err := os.Remove(tempPath); err != nil {
			return fmt.Errorf("remove local temporary file: %w", err)
		}
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("destination %q already exists; use --force to overwrite", destination)
	}

	source, err := os.Open(tempPath)
	if err != nil {
		return fmt.Errorf("open local temporary file: %w", err)
	}
	defer source.Close()
	target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("destination %q already exists; use --force to overwrite", destination)
		}
		return fmt.Errorf("create local destination: %w", err)
	}
	installed := false
	defer func() {
		_ = target.Close()
		if !installed {
			_ = os.Remove(destination)
		}
	}()
	if _, err := io.Copy(target, source); err != nil {
		return fmt.Errorf("install downloaded file: %w", err)
	}
	if err := target.Sync(); err != nil {
		return fmt.Errorf("flush local destination: %w", err)
	}
	if err := target.Close(); err != nil {
		return fmt.Errorf("close local destination: %w", err)
	}
	installed = true
	if err := os.Remove(tempPath); err != nil {
		return fmt.Errorf("remove local temporary file: %w", err)
	}
	return nil
}

func durationSeconds(duration time.Duration) int {
	if duration <= 0 {
		return 0
	}
	return int((duration + time.Second - 1) / time.Second)
}

func transferErrorResult(err error) (int, error) {
	var timeoutError *control.FileTransferTimeoutError
	if errors.As(err, &timeoutError) || errors.Is(err, context.DeadlineExceeded) {
		return 124, err
	}
	return 1, err
}

type transferProgress struct {
	mu          sync.Mutex
	label       string
	total       int64
	transferred int64
	initial     int64
	startedAt   time.Time
	lastUpdate  time.Time
	enabled     bool
}

func newTransferProgress(label string, total int64) *transferProgress {
	return &transferProgress{
		label: label, total: total, enabled: term.IsTerminal(int(os.Stderr.Fd())),
	}
}

func (p *transferProgress) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.enabled {
		return
	}
	p.startedAt = time.Now()
	p.renderLocked(true)
}

func (p *transferProgress) resumeFrom(offset int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initial = offset
	p.transferred = offset
}

func (p *transferProgress) setTotal(total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total = total
}

func (p *transferProgress) update(transferred, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transferred = transferred
	if total >= 0 {
		p.total = total
	}
	p.renderLocked(false)
}

func (p *transferProgress) finish(success bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.enabled {
		return
	}
	p.renderLocked(true)
	if !success {
		fmt.Fprint(os.Stderr, " failed")
	}
	fmt.Fprintln(os.Stderr)
}

func (p *transferProgress) renderLocked(force bool) {
	if !p.enabled {
		return
	}
	now := time.Now()
	if !force && now.Sub(p.lastUpdate) < 100*time.Millisecond {
		return
	}
	p.lastUpdate = now
	elapsed := now.Sub(p.startedAt).Seconds()
	rate := float64(0)
	if elapsed > 0 {
		currentBytes := max(p.transferred-p.initial, int64(0))
		rate = float64(currentBytes) / elapsed
	}
	if p.total > 0 {
		percent := float64(p.transferred) * 100 / float64(p.total)
		fmt.Fprintf(
			os.Stderr, "\r%s: %6.1f%%  %s/%s  %s/s",
			p.label, percent, formatByteCount(p.transferred),
			formatByteCount(p.total), formatByteCount(int64(rate)),
		)
		return
	}
	fmt.Fprintf(
		os.Stderr, "\r%s: %s  %s/s",
		p.label, formatByteCount(p.transferred), formatByteCount(int64(rate)),
	)
}

func formatByteCount(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	divisor := int64(unit)
	suffix := "KiB"
	for _, next := range []string{"MiB", "GiB", "TiB"} {
		if bytes < divisor*unit {
			break
		}
		divisor *= unit
		suffix = next
	}
	return fmt.Sprintf("%.1f %s", float64(bytes)/float64(divisor), suffix)
}

func listCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: sshell list")
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	response, err := client.List(ctx)
	if err != nil {
		return 1, err
	}

	table := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tTARGET\tSTATE\tLAST USED")
	for _, conn := range response.Connections {
		state := "reconnecting"
		if conn.Saved {
			state = "saved"
		}
		if conn.Connected {
			state = "connected"
		}
		fmt.Fprintf(table, "%s\t%s@%s\t%s\t%s\n",
			conn.Name, conn.User, conn.Target, state, formatTime(conn.LastUsedAt))
		if conn.LastError != "" {
			fmt.Fprintf(table, "\t\t  error: %s\t\n", conn.LastError)
		}
	}
	_ = table.Flush()
	return 0, nil
}

func disconnectCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: sshell disconnect NAME")
	}
	client, err := daemon.EnsureClient(ctx, statePath)
	if err != nil {
		return 1, err
	}
	if err := client.Disconnect(ctx, args[0]); err != nil {
		return 1, err
	}
	fmt.Printf("disconnected %s\n", args[0])
	return 0, nil
}

func stopCommand(ctx context.Context, statePath string, args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: sshell stop")
	}
	client, err := daemon.ExistingClient(ctx, statePath)
	if err != nil {
		fmt.Println("daemon is not running")
		return 0, nil
	}
	if err := client.Stop(ctx); err != nil {
		return 1, err
	}
	fmt.Println("daemon stopped")
	return 0, nil
}

func daemonCommand(defaultStatePath string, args []string) (int, error) {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	statePath := flags.String("state", defaultStatePath, "daemon state file")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, errors.New("usage: sshell daemon [--state PATH]")
	}
	if err := daemon.Run(*statePath); err != nil {
		return 1, err
	}
	return 0, nil
}

func configuredStatePath() (string, error) {
	if path := os.Getenv("SSHELL_STATE"); path != "" {
		return path, nil
	}
	return control.DefaultStatePath()
}

func normalizeClientPath(path string) (string, error) {
	isHomeRelative := len(path) >= 2 && path[0] == '~' && (path[1] == '/' || path[1] == 92)
	if path == "" || path == "~" || isHomeRelative {
		return path, nil
	}
	return filepath.Abs(path)
}

func promptSecret(label string) (string, error) {
	fmt.Fprint(os.Stderr, label)
	value, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	return string(value), nil
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return "-"
	}
	return value.Local().Format("2006-01-02 15:04:05")
}

func formatJobStatus(job control.JobInfo) string {
	status := string(job.Status)
	if job.ExitCode != nil {
		status += fmt.Sprintf(" (%d)", *job.ExitCode)
	}
	return status
}

func formatJobCommand(command string) string {
	command = strings.Join(strings.Fields(command), " ")
	const limit = 72
	runes := []rune(command)
	if len(runes) <= limit {
		return command
	}
	return string(runes[:limit-1]) + "…"
}

func printUsage(output io.Writer) {
	fmt.Fprintln(output, `sshell maintains reusable SSH connections in a background daemon.

Usage:
  sshell connect [options] NAME [USER@]HOST[:PORT]
  sshell exec [--timeout 30s] [--detach] NAME COMMAND...
  sshell jobs
  sshell attach JOB_ID
  sshell cancel JOB_ID
  sshell cp [options] SOURCE DESTINATION
  sshell list
  sshell disconnect NAME
  sshell stop

Connect options:
  -i, --identity PATH     private key (default: ~/.ssh/id_ed25519, id_ecdsa, or id_rsa)
      --password          SSH password; pass a value (--password=secret) to use
                           it directly, or omit it to prompt securely
      --ask-passphrase    securely prompt for a private-key passphrase
	  --known-hosts PATH  known_hosts file (default: ~/.ssh/known_hosts)
	  --accept-new        record an unknown host key on first connect, then verify strictly
	  --insecure          skip host-key verification (unsafe)
	  --no-save           keep this connection only until the daemon stops
	  --save-password     store the password in the OS keyring for auto-reconnect,
	                      instead of prompting again on daemon restart (implies
	                      saving the profile; on headless Linux this needs
	                      SSHELL_FILE_KEYRING=1 for a weaker encrypted-file keyring)

Exec options:
      --timeout DURATION  stop after remote runtime (max 24h; timeout exit code 124)
      --detach            run in the daemon and print a job ID

Copy syntax:
  LOCAL_PATH NAME:REMOTE_PATH    upload one file
  NAME:REMOTE_PATH LOCAL_PATH    download one file

Copy options:
      --timeout DURATION  limit the entire transfer (max 24h; timeout exit code 124)
      --force             overwrite the destination without prompting
      --resume            resume an interrupted single-file transfer
  -r, --recursive         copy a directory as one streamed archive
      --exclude PATTERN   exclude a relative path or basename (repeatable)
      --links STRATEGY    symbolic links: skip (default) or preserve`)
}
