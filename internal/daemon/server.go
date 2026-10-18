package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"sshell/internal/control"
	"sshell/internal/filelock"
	jobmanager "sshell/internal/jobs"
	"sshell/internal/secretring"
	"sshell/internal/sshpool"
)

type server struct {
	token         string
	manager       *sshpool.Manager
	jobs          *jobmanager.Manager
	profiles      *control.ProfileStore
	secrets       secretring.Ring
	profileMu     sync.RWMutex
	profileErrors map[string]string
	shutdown      chan struct{}
	stopOnce      sync.Once
}

var ErrDaemonAlreadyRunning = errors.New("sshell daemon is already running")

func Run(statePath string) error {
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return fmt.Errorf("create daemon directory: %w", err)
	}
	daemonLock, acquired, err := filelock.Try(statePath + ".lock")
	if err != nil {
		return fmt.Errorf("lock daemon state: %w", err)
	}
	if !acquired {
		return ErrDaemonAlreadyRunning
	}
	defer daemonLock.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for local clients: %w", err)
	}
	defer listener.Close()

	token, err := randomToken()
	if err != nil {
		return err
	}
	state := control.DaemonState{
		Version:   control.APIVersion,
		Address:   listener.Addr().String(),
		Token:     token,
		PID:       os.Getpid(),
		StartedAt: time.Now(),
	}
	if err := control.WriteState(statePath, state); err != nil {
		return err
	}

	sshManager := sshpool.NewManager()
	jobs, err := jobmanager.New(filepath.Dir(statePath), sshManager)
	if err != nil {
		sshManager.Close()
		_ = os.Remove(statePath)
		return err
	}
	app := &server{
		token: token, manager: sshManager, jobs: jobs,
		profiles:      control.NewProfileStore(control.ProfilesPath(statePath)),
		profileErrors: make(map[string]string), shutdown: make(chan struct{}),
	}
	secrets, err := secretring.Open(filepath.Dir(statePath), secretring.AllowFileFallback())
	if err != nil {
		log.Printf("open secret store: %v", err)
	} else {
		app.secrets = secrets
	}
	app.restoreProfiles()
	httpServer := &http.Server{
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	var result error
	select {
	case result = <-serveErr:
	case <-app.shutdown:
	case <-signals:
	}

	app.jobs.Close()
	app.manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)

	if current, err := control.ReadState(statePath); err == nil && current.Token == token {
		_ = os.Remove(statePath)
	}
	return result
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", s.health)
	mux.HandleFunc("/v1/connect", s.connect)
	mux.HandleFunc("/v1/exec", s.exec)
	mux.HandleFunc("/v1/jobs/start", s.startJob)
	mux.HandleFunc("/v1/jobs", s.listJobs)
	mux.HandleFunc("/v1/jobs/attach", s.attachJob)
	mux.HandleFunc("/v1/jobs/cancel", s.cancelJob)
	mux.HandleFunc("/v1/files/upload", s.uploadFile)
	mux.HandleFunc("/v1/files/upload-status", s.uploadStatus)
	mux.HandleFunc("/v1/files/download", s.downloadFile)
	mux.HandleFunc("/v1/files/info", s.fileInfo)
	mux.HandleFunc("/v1/files/upload-tree", s.uploadTree)
	mux.HandleFunc("/v1/files/download-tree", s.downloadTree)
	mux.HandleFunc("/v1/connections", s.connections)
	mux.HandleFunc("/v1/disconnect", s.disconnect)
	mux.HandleFunc("/v1/stop", s.stop)
	return s.authenticate(mux)
}

func (s *server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer " + s.token
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) connect(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.ConnectRequest
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.manager.Connect(ctx, req); err != nil {
		var hostKeyErr *control.HostKeyIssueError
		if errors.As(err, &hostKeyErr) {
			writeJSON(w, http.StatusBadGateway, control.ConnectErrorBody{
				Error:   err.Error(),
				HostKey: &hostKeyErr.Issue,
			})
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	persisted := shouldPersistProfile(req)
	if err := s.persistProfile(req); err != nil {
		_ = s.manager.Disconnect(req.Name)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setProfileError(req.Name, nil)
	writeJSON(w, http.StatusOK, control.ConnectResponse{Persisted: persisted})
}

// persistProfile stores the connection profile for auto-recovery. Temporary
// connections (password, passphrase, or --no-save) leave any previously
// saved profile untouched: only an explicit disconnect removes saved config.
// --save-password connections additionally write the password to the secret
// store; the profile itself never contains the secret.
func (s *server) persistProfile(req control.ConnectRequest) error {
	if !shouldPersistProfile(req) {
		return nil
	}
	if req.SavePassword {
		if s.secrets == nil {
			return errors.New(
				"cannot save password: OS keyring unavailable; set " +
					secretring.FileKeyringEnv + "=1 to enable the weaker encrypted-file fallback",
			)
		}
		if err := s.secrets.Store(req.Name, req.Password); err != nil {
			return fmt.Errorf("cannot save password: %w", err)
		}
	}
	profile := control.ProfileFromConnectRequest(req)
	if err := s.profiles.Upsert(profile); err != nil {
		if req.SavePassword && s.secrets != nil {
			// Do not leave an orphaned secret behind with no profile pointing
			// at it; best-effort cleanup so the keyring does not accumulate.
			if deleteErr := s.secrets.Delete(req.Name); deleteErr != nil {
				log.Printf("clean up saved password for connection %s: %v", req.Name, deleteErr)
			}
		}
		return err
	}
	return nil
}

func (s *server) exec(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.ExecRequest
	if !decode(w, r, &req) {
		return
	}

	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "timeout must be between 0 and 86400 seconds")
		return
	}

	w.Header().Set("Content-Type", control.ExecStreamMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = flusher.Flush
		flush()
	}
	stream := control.NewStreamEncoder(w, flush)
	exitCode, err := s.manager.ExecStream(r.Context(), req, stream.Stdout(), stream.Stderr())
	if err != nil {
		var timeoutError *control.CommandTimeoutError
		if errors.As(err, &timeoutError) {
			_ = stream.Timeout(timeoutError.Limit)
		} else {
			_ = stream.Error(err)
		}
		return
	}
	_ = stream.Exit(exitCode)
}

func (s *server) startJob(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.ExecRequest
	if !decode(w, r, &req) {
		return
	}
	job, err := s.jobs.Start(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, control.StartJobResponse{Job: job})
}

func (s *server) listJobs(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, control.JobsResponse{Jobs: s.jobs.List()})
}

func (s *server) attachJob(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.JobIDRequest
	if !decode(w, r, &req) {
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "job ID is required")
		return
	}
	if _, ok := s.jobs.Info(req.ID); !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("job %q does not exist", req.ID))
		return
	}

	w.Header().Set("Content-Type", control.ExecStreamMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = flusher.Flush
		flush()
	}
	if err := s.jobs.Attach(r.Context(), req.ID, w, flush); err != nil && !errors.Is(err, context.Canceled) {
		_ = control.NewStreamEncoder(w, flush).Error(err)
	}
}

func (s *server) cancelJob(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.JobIDRequest
	if !decode(w, r, &req) {
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "job ID is required")
		return
	}
	job, err := s.jobs.Cancel(req.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *server) uploadFile(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	query := r.URL.Query()
	size, err := strconv.ParseInt(query.Get("size"), 10, 64)
	if err != nil || size < 0 {
		writeError(w, http.StatusBadRequest, "invalid file size")
		return
	}
	overwrite, err := strconv.ParseBool(query.Get("overwrite"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid overwrite option")
		return
	}
	resume := false
	if value := query.Get("resume"); value != "" {
		resume, err = strconv.ParseBool(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid resume option")
			return
		}
	}
	resumeOffset := int64(0)
	if value := query.Get("resume_offset"); value != "" {
		resumeOffset, err = strconv.ParseInt(value, 10, 64)
		if err != nil || resumeOffset < 0 || resumeOffset > size {
			writeError(w, http.StatusBadRequest, "invalid resume offset")
			return
		}
	}
	if !resume && resumeOffset != 0 {
		writeError(w, http.StatusBadRequest, "resume offset requires resume mode")
		return
	}
	timeoutSeconds, err := strconv.Atoi(query.Get("timeout_seconds"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid timeout")
		return
	}
	if timeoutSeconds < 0 || timeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "timeout must be between 0 and 86400 seconds")
		return
	}
	if query.Get("name") == "" || query.Get("remote_path") == "" ||
		query.Get("source_name") == "" {
		writeError(w, http.StatusBadRequest, "connection name, remote path, and source name are required")
		return
	}
	if r.ContentLength != size-resumeOffset {
		writeError(w, http.StatusBadRequest, "request content length does not match file size")
		return
	}
	req := control.UploadRequest{
		Name: query.Get("name"), RemotePath: query.Get("remote_path"),
		SourceName: query.Get("source_name"), Size: size, Overwrite: overwrite,
		Resume: resume, ResumeOffset: resumeOffset, SourceID: query.Get("source_id"),
		TimeoutSeconds: timeoutSeconds,
	}
	response, err := s.manager.UploadFile(r.Context(), req, r.Body)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) uploadStatus(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.UploadRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" || req.RemotePath == "" || req.SourceName == "" {
		writeError(w, http.StatusBadRequest, "connection name, remote path, and source name are required")
		return
	}
	response, err := s.manager.PrepareUpload(r.Context(), req)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) fileInfo(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.DownloadRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "connection name and remote path are required")
		return
	}
	response, err := s.manager.RemoteFileInfo(r.Context(), req)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) downloadFile(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.DownloadRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "connection name and remote path are required")
		return
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "timeout must be between 0 and 86400 seconds")
		return
	}
	transferCtx := r.Context()
	cancel := func() {}
	if req.TimeoutSeconds > 0 {
		transferCtx, cancel = context.WithTimeout(
			r.Context(), time.Duration(req.TimeoutSeconds)*time.Second,
		)
	}
	defer cancel()
	info, err := s.manager.RemoteFileInfo(transferCtx, req)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}
	if req.Resume && (info.Bytes != req.ExpectedSize ||
		info.ModifiedUnixNano != req.ExpectedModifiedUnixNano) {
		writeError(w, http.StatusPreconditionFailed, "remote source changed before resumed download")
		return
	}
	if req.ResumeOffset < 0 || req.ResumeOffset > info.Bytes {
		writeError(w, http.StatusBadRequest, "invalid resume offset")
		return
	}

	w.Header().Set("Content-Type", control.FileStreamMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(control.FileSizeHeader, strconv.FormatInt(info.Bytes, 10))
	w.Header().Set(
		control.FileModifiedHeader, strconv.FormatInt(info.ModifiedUnixNano, 10),
	)
	w.WriteHeader(http.StatusOK)
	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = flusher.Flush
		flush()
	}
	stream := control.NewStreamEncoder(w, flush)
	response, err := s.manager.DownloadFile(transferCtx, req, stream.Stdout())
	if err != nil {
		var timeoutError *control.FileTransferTimeoutError
		var mismatchError *control.ResumePrefixMismatchError
		if errors.As(err, &timeoutError) {
			_ = stream.TransferTimeout(timeoutError.Limit)
		} else if errors.As(err, &mismatchError) {
			_ = stream.ResumeMismatch()
		} else {
			_ = stream.Error(err)
		}
		return
	}
	if response.Bytes != info.Bytes {
		_ = stream.Error(fmt.Errorf(
			"remote file size changed during download: expected %d bytes, received %d",
			info.Bytes, response.Bytes,
		))
		return
	}
	_ = stream.Exit(0)
}

func writeFileTransferError(w http.ResponseWriter, err error) {
	if errors.Is(err, sshpool.ErrDestinationExists) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, sshpool.ErrTransferActive) {
		writeError(w, http.StatusLocked, err.Error())
		return
	}
	if errors.Is(err, sshpool.ErrResumeState) {
		writeError(w, http.StatusPreconditionFailed, err.Error())
		return
	}
	var timeoutError *control.FileTransferTimeoutError
	if errors.As(err, &timeoutError) {
		writeError(w, http.StatusRequestTimeout, timeoutError.Error())
		return
	}
	if errors.Is(err, context.Canceled) {
		writeError(w, http.StatusRequestTimeout, "file transfer canceled")
		return
	}
	writeError(w, http.StatusBadGateway, err.Error())
}

func (s *server) uploadTree(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	query := r.URL.Query()
	overwrite, err := strconv.ParseBool(query.Get("overwrite"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid overwrite option")
		return
	}
	timeoutSeconds, err := strconv.Atoi(query.Get("timeout_seconds"))
	if err != nil || timeoutSeconds < 0 || timeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "timeout must be between 0 and 86400 seconds")
		return
	}
	if query.Get("name") == "" || query.Get("remote_path") == "" ||
		query.Get("source_name") == "" {
		writeError(
			w, http.StatusBadRequest,
			"connection name, remote path, and source directory name are required",
		)
		return
	}
	response, err := s.manager.UploadTree(r.Context(), control.TreeUploadRequest{
		Name: query.Get("name"), RemotePath: query.Get("remote_path"),
		SourceName: query.Get("source_name"), Overwrite: overwrite,
		TimeoutSeconds: timeoutSeconds,
	}, r.Body)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *server) downloadTree(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.TreeDownloadRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" || req.RemotePath == "" {
		writeError(w, http.StatusBadRequest, "connection name and remote path are required")
		return
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		writeError(w, http.StatusBadRequest, "timeout must be between 0 and 86400 seconds")
		return
	}
	transferCtx := r.Context()
	cancel := func() {}
	if req.TimeoutSeconds > 0 {
		transferCtx, cancel = context.WithTimeout(
			r.Context(), time.Duration(req.TimeoutSeconds)*time.Second,
		)
	}
	defer cancel()
	info, err := s.manager.RemoteTreeInfo(transferCtx, req)
	if err != nil {
		writeFileTransferError(w, err)
		return
	}

	w.Header().Set("Content-Type", control.TreeStreamMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(control.TreeBytesHeader, strconv.FormatInt(info.Bytes, 10))
	w.Header().Set(control.TreeFilesHeader, strconv.FormatInt(info.Files, 10))
	w.Header().Set(control.TreeDirectoriesHeader, strconv.FormatInt(info.Directories, 10))
	w.Header().Set(control.TreeSymlinksHeader, strconv.FormatInt(info.Symlinks, 10))
	w.WriteHeader(http.StatusOK)
	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = flusher.Flush
		flush()
	}
	stream := control.NewStreamEncoder(w, flush)
	response, err := s.manager.DownloadTree(transferCtx, req, stream.Stdout())
	if err != nil {
		var timeoutError *control.FileTransferTimeoutError
		if errors.As(err, &timeoutError) {
			_ = stream.TransferTimeout(timeoutError.Limit)
		} else {
			_ = stream.Error(err)
		}
		return
	}
	if response.Bytes != info.Bytes || response.Files != info.Files ||
		response.Directories != info.Directories || response.Symlinks != info.Symlinks {
		_ = stream.Error(errors.New("remote directory changed during download"))
		return
	}
	_ = stream.Exit(0)
}

func (s *server) connections(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	connections := s.manager.List()
	profiles, err := s.profiles.List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byName := make(map[string]int, len(connections))
	for index := range connections {
		byName[connections[index].Name] = index
	}
	for _, profile := range profiles {
		if index, ok := byName[profile.Name]; ok {
			connections[index].Saved = true
			continue
		}
		info := control.ConnectionInfo{
			Name: profile.Name, Target: profile.Target, User: profile.User, Saved: true,
			LastError: s.profileError(profile.Name),
		}
		if target, err := sshpool.ParseTarget(profile.Target, profile.User); err == nil {
			info.Target = target.Address
			info.User = target.User
		}
		connections = append(connections, info)
	}
	sort.Slice(connections, func(i, j int) bool { return connections[i].Name < connections[j].Name })
	writeJSON(w, http.StatusOK, control.ListResponse{Connections: connections})
}

func (s *server) disconnect(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var req control.DisconnectRequest
	if !decode(w, r, &req) {
		return
	}
	removed, err := s.profiles.Remove(req.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	disconnectErr := s.manager.Disconnect(req.Name)
	if disconnectErr != nil && !removed {
		writeError(w, http.StatusNotFound, disconnectErr.Error())
		return
	}
	s.setProfileError(req.Name, nil)
	if removed && s.secrets != nil {
		if err := s.secrets.Delete(req.Name); err != nil {
			log.Printf("delete saved password for connection %s: %v", req.Name, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func shouldPersistProfile(req control.ConnectRequest) bool {
	return !req.NoSave && ((req.Password == "" && req.Passphrase == "") || req.SavePassword)
}

func (s *server) restoreProfiles() {
	profiles, err := s.profiles.List()
	if err != nil {
		log.Printf("load saved connections: %v", err)
		return
	}
	for _, profile := range profiles {
		req := profile.ConnectRequest()
		if profile.PasswordSaved {
			if s.secrets == nil {
				err := errors.New(
					"saved password unavailable (OS keyring not available in this session); reconnect with --save-password",
				)
				s.setProfileError(profile.Name, err)
				log.Printf("restore connection %s: %v", profile.Name, err)
				continue
			}
			secret, err := s.secrets.Get(profile.KeyringAccount())
			if err != nil {
				err = fmt.Errorf(
					"saved password unavailable: %w (stored on a different user or machine); reconnect with --save-password",
					err,
				)
				s.setProfileError(profile.Name, err)
				log.Printf("restore connection %s: %v", profile.Name, err)
				continue
			}
			req.Password = secret
		}
		if err := s.manager.Restore(req); err != nil {
			s.setProfileError(profile.Name, err)
			log.Printf("restore connection %s: %v", profile.Name, err)
		}
	}
}

func (s *server) setProfileError(name string, err error) {
	s.profileMu.Lock()
	defer s.profileMu.Unlock()
	if err == nil {
		delete(s.profileErrors, name)
		return
	}
	s.profileErrors[name] = err.Error()
}

func (s *server) profileError(name string) string {
	s.profileMu.RLock()
	defer s.profileMu.RUnlock()
	return s.profileErrors[name]
}

func (s *server) stop(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.stopOnce.Do(func() { close(s.shutdown) })
}

func method(w http.ResponseWriter, r *http.Request, expected string) bool {
	if r.Method == expected {
		return true
	}
	w.Header().Set("Allow", expected)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return false
	}
	return true
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, control.ErrorResponse{Error: message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func randomToken() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", fmt.Errorf("generate daemon token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}
