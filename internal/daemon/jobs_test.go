package daemon

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"sshell/internal/control"
	jobmanager "sshell/internal/jobs"
)

type daemonJobRunner struct{}

func (daemonJobRunner) ExecStream(
	_ context.Context,
	_ control.ExecRequest,
	stdout io.Writer,
	stderr io.Writer,
) (int, error) {
	_, _ = io.WriteString(stdout, "job stdout\n")
	_, _ = io.WriteString(stderr, "job stderr\n")
	return 3, nil
}

func TestBackgroundJobHTTPFlow(t *testing.T) {
	jobs, err := jobmanager.New(t.TempDir(), daemonJobRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer jobs.Close()

	app := &server{token: "test-token", jobs: jobs, shutdown: make(chan struct{})}
	httpServer := httptest.NewServer(app.routes())
	defer httpServer.Close()
	client := control.NewClient(control.DaemonState{
		Address: strings.TrimPrefix(httpServer.URL, "http://"),
		Token:   "test-token",
	})

	started, err := client.StartJob(context.Background(), control.ExecRequest{
		Name: "prod", Command: "deploy", TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if started.Job.ID == "" {
		t.Fatalf("started job = %#v", started.Job)
	}

	var stdout, stderr bytes.Buffer
	code, err := client.AttachJob(
		context.Background(), started.Job.ID, &stdout, &stderr,
	)
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 || stdout.String() != "job stdout\n" || stderr.String() != "job stderr\n" {
		t.Fatalf("attach: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	listed, err := client.Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Jobs) != 1 || listed.Jobs[0].Status != control.JobExited {
		t.Fatalf("jobs = %#v", listed.Jobs)
	}
}
