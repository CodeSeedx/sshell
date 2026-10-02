package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"sshell/internal/control"
	"sshell/internal/filetree"
)

const maxLocalTreeEntries = 100000

type stringListFlag []string

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

type treeClientResult struct {
	response control.TreeTransferResponse
	err      error
}

func validateRecursiveOptions(recursive bool, links string, excludes []string) error {
	if !recursive {
		return nil
	}
	if err := filetree.ValidateLinkStrategy(links); err != nil {
		return err
	}
	if err := filetree.ValidatePatterns(excludes); err != nil {
		return fmt.Errorf("invalid exclude pattern: %w", err)
	}
	return nil
}

func uploadTreeCommand(
	ctx context.Context,
	client *control.Client,
	localPath string,
	destination copyEndpoint,
	timeoutSeconds int,
	force bool,
	excludes []string,
	links string,
) (int, error) {
	root, err := filepath.Abs(localPath)
	if err != nil {
		return 1, fmt.Errorf("resolve local source directory: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return 1, fmt.Errorf("inspect local source directory: %w", err)
	}
	if !info.IsDir() {
		return 1, fmt.Errorf("local source %q is not a directory", root)
	}
	expected, err := scanLocalTree(root, excludes, links)
	if err != nil {
		return 1, err
	}
	request := control.TreeUploadRequest{
		Name: destination.connection, RemotePath: destination.path,
		SourceName: filepath.Base(root), Overwrite: force,
		TimeoutSeconds: timeoutSeconds,
	}
	upload := func() (control.TreeTransferResponse, error) {
		progress := newTransferProgress("upload", expected.Bytes)
		progress.start()
		reader, writer := io.Pipe()
		archiveDone := make(chan error, 1)
		go func() {
			err := writeLocalTreeArchive(
				ctx, root, excludes, links, writer, progress,
			)
			_ = writer.CloseWithError(err)
			archiveDone <- err
		}()
		response, uploadErr := client.UploadTree(ctx, request, reader)
		_ = reader.CloseWithError(uploadErr)
		archiveErr := <-archiveDone
		if uploadErr == nil && archiveErr != nil {
			uploadErr = archiveErr
		}
		var existsError *control.DestinationExistsError
		progress.finish(uploadErr == nil || errors.As(uploadErr, &existsError))
		return response, uploadErr
	}

	response, err := upload()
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
		response, err = upload()
	}
	if err != nil {
		return transferErrorResult(err)
	}
	if !sameTreeStats(response, expected) {
		return 1, fmt.Errorf(
			"uploaded directory metadata mismatch: local=%s remote=%s",
			formatTreeStats(expected), formatTreeStats(response),
		)
	}
	fmt.Printf(
		"uploaded directory %s -> %s:%s (%s)\n",
		root, destination.connection, response.Path, formatTreeStats(response),
	)
	return 0, nil
}

func downloadTreeCommand(
	ctx context.Context,
	client *control.Client,
	source copyEndpoint,
	localPath string,
	timeoutSeconds int,
	force bool,
	excludes []string,
	links string,
) (int, error) {
	target, exists, err := resolveLocalTreeTarget(localPath, source.path)
	if err != nil {
		return 1, err
	}
	overwrite := force
	if exists && !overwrite {
		confirmed, confirmErr := confirmOverwrite(target)
		if confirmErr != nil {
			return 1, confirmErr
		}
		if !confirmed {
			fmt.Println("copy canceled")
			return 0, nil
		}
		overwrite = true
	}
	tempRoot, err := os.MkdirTemp(
		filepath.Dir(target), "."+filepath.Base(target)+".sshell-*.part",
	)
	if err != nil {
		return 1, fmt.Errorf("create local temporary directory: %w", err)
	}
	keepTemp := true
	defer func() {
		if keepTemp {
			_ = os.RemoveAll(tempRoot)
		}
	}()

	progress := newTransferProgress("download", -1)
	progress.start()
	reader, writer := io.Pipe()
	clientDone := make(chan treeClientResult, 1)
	go func() {
		response, err := client.DownloadTree(
			ctx,
			control.TreeDownloadRequest{
				Name: source.connection, RemotePath: source.path,
				Excludes: excludes, Links: links, TimeoutSeconds: timeoutSeconds,
			},
			writer,
			func(info control.TreeTransferResponse) {
				progress.setTotal(info.Bytes)
			},
		)
		_ = writer.CloseWithError(err)
		clientDone <- treeClientResult{response: response, err: err}
	}()
	extracted, extractErr := extractLocalTreeArchive(
		ctx, reader, tempRoot, links, progress,
	)
	if extractErr != nil {
		_ = reader.CloseWithError(extractErr)
	} else {
		_ = reader.Close()
	}
	result := <-clientDone
	success := result.err == nil && extractErr == nil
	progress.finish(success)
	if result.err != nil {
		var timeoutError *control.FileTransferTimeoutError
		if errors.As(result.err, &timeoutError) ||
			errors.Is(result.err, context.DeadlineExceeded) {
			return transferErrorResult(result.err)
		}
		if extractErr == nil {
			return 1, result.err
		}
	}
	if extractErr != nil {
		return 1, extractErr
	}
	if !sameTreeStats(result.response, extracted) {
		return 1, fmt.Errorf(
			"downloaded directory metadata mismatch: remote=%s local=%s",
			formatTreeStats(result.response), formatTreeStats(extracted),
		)
	}
	if err := commitLocalTree(tempRoot, target, exists && overwrite); err != nil {
		return 1, err
	}
	keepTemp = false
	fmt.Printf(
		"downloaded directory %s:%s -> %s (%s)\n",
		source.connection, source.path, target, formatTreeStats(extracted),
	)
	return 0, nil
}

func scanLocalTree(
	root string,
	excludes []string,
	links string,
) (control.TreeTransferResponse, error) {
	response := control.TreeTransferResponse{Path: root, Directories: 1}
	entries := 0
	err := filepath.WalkDir(root, func(localPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if localPath == root {
			return nil
		}
		relative, err := filepath.Rel(root, localPath)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if filetree.MatchExcluded(relative, excludes) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		entries++
		if entries > maxLocalTreeEntries {
			return fmt.Errorf("local directory exceeds %d entries", maxLocalTreeEntries)
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect local path %q: %w", localPath, err)
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if links == filetree.LinksSkip {
				return nil
			}
			target, err := os.Readlink(localPath)
			if err != nil {
				return fmt.Errorf("read local symbolic link %q: %w", localPath, err)
			}
			if _, err := filetree.CleanSymlinkTarget(relative, target); err != nil {
				return fmt.Errorf("unsafe local symbolic link %q: %w", localPath, err)
			}
			response.Symlinks++
		case info.IsDir():
			response.Directories++
		case info.Mode().IsRegular():
			response.Files++
			response.Bytes += info.Size()
		default:
			return fmt.Errorf("local path %q has an unsupported file type", localPath)
		}
		return nil
	})
	if err != nil {
		return control.TreeTransferResponse{}, fmt.Errorf("scan local directory: %w", err)
	}
	return response, nil
}

func writeLocalTreeArchive(
	ctx context.Context,
	root string,
	excludes []string,
	links string,
	destination io.Writer,
	progress *transferProgress,
) error {
	writer := tar.NewWriter(destination)
	var transferred int64
	walkErr := filepath.WalkDir(root, func(localPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if localPath == root {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		relative, err := filepath.Rel(root, localPath)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if filetree.MatchExcluded(relative, excludes) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect local path %q: %w", localPath, err)
		}
		linkTarget := ""
		if info.Mode()&os.ModeSymlink != 0 {
			if links == filetree.LinksSkip {
				return nil
			}
			linkTarget, err = os.Readlink(localPath)
			if err != nil {
				return fmt.Errorf("read local symbolic link %q: %w", localPath, err)
			}
			linkTarget, err = filetree.CleanSymlinkTarget(relative, linkTarget)
			if err != nil {
				return fmt.Errorf("unsafe local symbolic link %q: %w", localPath, err)
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("local path %q has an unsupported file type", localPath)
		}
		header, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return fmt.Errorf("archive local path %q: %w", localPath, err)
		}
		header.Name = relative
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(localPath)
		if err != nil {
			return fmt.Errorf("open local file %q: %w", localPath, err)
		}
		reader := &treeProgressReader{
			ctx: ctx, source: file, transferred: &transferred,
			total: progress.total, progress: progress,
		}
		written, copyErr := io.CopyN(writer, reader, info.Size())
		if copyErr == nil && written != info.Size() {
			copyErr = io.ErrUnexpectedEOF
		}
		var extra [1]byte
		extraBytes, extraErr := file.Read(extra[:])
		closeErr := file.Close()
		if copyErr != nil {
			return fmt.Errorf("archive local file %q: %w", localPath, copyErr)
		}
		if extraBytes != 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
			return fmt.Errorf("local file %q changed size during transfer", localPath)
		}
		if closeErr != nil {
			return fmt.Errorf("close local file %q: %w", localPath, closeErr)
		}
		return nil
	})
	if walkErr != nil {
		_ = writer.Close()
		return fmt.Errorf("archive local directory: %w", walkErr)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("finish local directory archive: %w", err)
	}
	return nil
}

type treeProgressReader struct {
	ctx         context.Context
	source      io.Reader
	transferred *int64
	total       int64
	progress    *transferProgress
}

func (r *treeProgressReader) Read(data []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
	}
	read, err := r.source.Read(data)
	if read > 0 {
		*r.transferred += int64(read)
		r.progress.update(*r.transferred, r.total)
	}
	return read, err
}

func extractLocalTreeArchive(
	ctx context.Context,
	archive io.Reader,
	root string,
	links string,
	progress *transferProgress,
) (control.TreeTransferResponse, error) {
	reader := tar.NewReader(archive)
	response := control.TreeTransferResponse{Directories: 1}
	kinds := make(map[string]byte)
	var directoryModes []struct {
		path string
		mode os.FileMode
	}
	entries := 0
	for {
		select {
		case <-ctx.Done():
			return control.TreeTransferResponse{}, ctx.Err()
		default:
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("read directory archive: %w", err)
		}
		entries++
		if entries > maxLocalTreeEntries {
			return control.TreeTransferResponse{}, fmt.Errorf(
				"directory archive exceeds %d entries", maxLocalTreeEntries,
			)
		}
		relative, err := filetree.CleanRelative(header.Name)
		if err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("unsafe archive path %q: %w", header.Name, err)
		}
		if _, exists := kinds[relative]; exists {
			return control.TreeTransferResponse{}, fmt.Errorf("duplicate archive path %q", relative)
		}
		if localParentIsSymlink(relative, kinds) {
			return control.TreeTransferResponse{}, fmt.Errorf(
				"archive path %q is nested below a symbolic link", relative,
			)
		}
		fullPath := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("create local parent directory: %w", err)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(fullPath, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return control.TreeTransferResponse{}, fmt.Errorf("create local directory: %w", err)
			}
			kinds[relative] = tar.TypeDir
			response.Directories++
			directoryModes = append(directoryModes, struct {
				path string
				mode os.FileMode
			}{path: fullPath, mode: os.FileMode(header.Mode).Perm()})
		case tar.TypeReg, tar.TypeRegA:
			file, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("create local file: %w", err)
			}
			writer := &treeProgressWriter{
				ctx: ctx, destination: file, response: &response, progress: progress,
			}
			written, copyErr := io.CopyN(writer, reader, header.Size)
			syncErr := file.Sync()
			closeErr := file.Close()
			if copyErr != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("extract local file: %w", copyErr)
			}
			if syncErr != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("flush local file: %w", syncErr)
			}
			if closeErr != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("close local file: %w", closeErr)
			}
			if err := os.Chmod(fullPath, os.FileMode(header.Mode).Perm()); err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("set local file mode: %w", err)
			}
			if !header.ModTime.IsZero() {
				if err := os.Chtimes(fullPath, header.ModTime, header.ModTime); err != nil {
					return control.TreeTransferResponse{}, fmt.Errorf("set local file time: %w", err)
				}
			}
			kinds[relative] = tar.TypeReg
			response.Files++
			if written != header.Size {
				return control.TreeTransferResponse{}, io.ErrUnexpectedEOF
			}
		case tar.TypeSymlink:
			if links != filetree.LinksPreserve {
				return control.TreeTransferResponse{}, fmt.Errorf(
					"unexpected symbolic link %q in directory archive", relative,
				)
			}
			target, err := filetree.CleanSymlinkTarget(relative, header.Linkname)
			if err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf(
					"unsafe symbolic link %q: %w", relative, err,
				)
			}
			if err := os.Symlink(filepath.FromSlash(target), fullPath); err != nil {
				return control.TreeTransferResponse{}, fmt.Errorf("create local symbolic link: %w", err)
			}
			kinds[relative] = tar.TypeSymlink
			response.Symlinks++
		default:
			return control.TreeTransferResponse{}, fmt.Errorf(
				"unsupported archive entry type %d for %q", header.Typeflag, relative,
			)
		}
	}
	for index := len(directoryModes) - 1; index >= 0; index-- {
		if err := os.Chmod(directoryModes[index].path, directoryModes[index].mode); err != nil {
			return control.TreeTransferResponse{}, fmt.Errorf("set local directory mode: %w", err)
		}
	}
	return response, nil
}

type treeProgressWriter struct {
	ctx         context.Context
	destination io.Writer
	response    *control.TreeTransferResponse
	progress    *transferProgress
}

func (w *treeProgressWriter) Write(data []byte) (int, error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
	}
	written, err := w.destination.Write(data)
	if written > 0 {
		w.response.Bytes += int64(written)
		w.progress.update(w.response.Bytes, -1)
	}
	return written, err
}

func resolveLocalTreeTarget(localPath, remotePath string) (string, bool, error) {
	absolute, err := filepath.Abs(localPath)
	if err != nil {
		return "", false, fmt.Errorf("resolve local destination: %w", err)
	}
	info, statErr := os.Lstat(absolute)
	if statErr == nil && info.IsDir() {
		name := path.Base(strings.TrimRight(remotePath, "/"))
		if name == "." || name == "/" || name == "" {
			return "", false, errors.New("cannot derive a local directory name from the remote path")
		}
		absolute = filepath.Join(absolute, name)
		info, statErr = os.Lstat(absolute)
	}
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", false, fmt.Errorf("inspect local destination: %w", statErr)
	}
	parentInfo, err := os.Stat(filepath.Dir(absolute))
	if err != nil {
		return "", false, fmt.Errorf("inspect local parent directory: %w", err)
	}
	if !parentInfo.IsDir() {
		return "", false, fmt.Errorf("local parent %q is not a directory", filepath.Dir(absolute))
	}
	return absolute, exists, nil
}

func commitLocalTree(tempRoot, target string, overwrite bool) error {
	if !overwrite {
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("destination %q already exists; use --force to overwrite", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect local destination: %w", err)
		}
		if err := os.Rename(tempRoot, target); err != nil {
			return fmt.Errorf("install local directory: %w", err)
		}
		return nil
	}
	backup, err := unusedLocalTreePath(target)
	if err != nil {
		return err
	}
	if err := os.Rename(target, backup); err != nil {
		return fmt.Errorf("prepare local directory replacement: %w", err)
	}
	if err := os.Rename(tempRoot, target); err != nil {
		_ = os.Rename(backup, target)
		return fmt.Errorf("install local directory: %w", err)
	}
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("remove replaced local directory: %w", err)
	}
	return nil
}

func unusedLocalTreePath(target string) (string, error) {
	temporary, err := os.MkdirTemp(
		filepath.Dir(target), "."+filepath.Base(target)+".sshell-*.backup",
	)
	if err != nil {
		return "", fmt.Errorf("reserve local backup path: %w", err)
	}
	if err := os.Remove(temporary); err != nil {
		return "", fmt.Errorf("release local backup path: %w", err)
	}
	return temporary, nil
}

func localParentIsSymlink(relative string, kinds map[string]byte) bool {
	parent := path.Dir(relative)
	for parent != "." && parent != "/" {
		if kinds[parent] == tar.TypeSymlink {
			return true
		}
		parent = path.Dir(parent)
	}
	return false
}

func sameTreeStats(left, right control.TreeTransferResponse) bool {
	return left.Bytes == right.Bytes && left.Files == right.Files &&
		left.Directories == right.Directories && left.Symlinks == right.Symlinks
}

func formatTreeStats(info control.TreeTransferResponse) string {
	return fmt.Sprintf(
		"%s, %d files, %d directories, %d symlinks",
		formatByteCount(info.Bytes), info.Files, info.Directories, info.Symlinks,
	)
}
