package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

func instanceFileHandler(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName := request.ProjectParam(r)
	name := r.PathValue("name")
	if shared.IsSnapshot(name) {
		return response.BadRequest(errors.New("Invalid instance name"))
	}

	// Redirect to correct server if needed.
	instanceType, err := urlInstanceTypeDetect(r)
	if err != nil {
		return response.SmartError(err)
	}

	resp, err := forwardedResponseIfInstanceIsRemote(r.Context(), s, projectName, name, instanceType)
	if err != nil {
		return response.SmartError(err)
	}

	if resp != nil {
		return resp
	}

	// Load the instance.
	inst, err := instance.LoadByProjectAndName(s, projectName, name)
	if err != nil {
		return response.SmartError(err)
	}

	// Parse and cleanup the path.
	path := r.FormValue("path")
	if path == "" {
		return response.BadRequest(errors.New("Missing path argument"))
	}

	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	switch r.Method {
	case "GET":
		return instanceFileGet(r.Context(), s, inst, path)
	case "HEAD":
		return instanceFileHead(inst, path)
	case "POST":
		return instanceFilePost(r.Context(), s, inst, path, r)
	case "DELETE":
		return instanceFileDelete(r.Context(), s, inst, path)
	default:
		return response.NotFound(fmt.Errorf("Method %q not found", r.Method))
	}
}

// instanceFileStat opens an SFTP client for the instance, stats the given path and prepares
// the common X-LXD-* response headers. On success the caller takes ownership of the returned
// client and is responsible for closing it. If a non-nil response is returned, it describes an
// error, the client has already been closed, and the other return values must be ignored.
func instanceFileStat(inst instance.Instance, path string) (client *sftp.Client, stat os.FileInfo, fileType string, headers map[string]string, resp response.Response) {
	// Get a SFTP client. Bind the cleanup hook to this local variable rather than the named
	// "client" result, so that error-path returns (which reset "client" to nil) cannot turn
	// the deferred Close into a nil pointer dereference.
	sftpClient, err := inst.FileSFTP()
	if err != nil {
		return nil, nil, "", nil, response.InternalError(err)
	}

	// Close the client on our own failures; on success the caller takes ownership.
	revert := revert.New()
	defer revert.Fail()
	revert.Add(func() { _ = sftpClient.Close() })

	// Get the file stats.
	stat, err = sftpClient.Lstat(path)
	if err != nil {
		return nil, nil, "", nil, response.SmartError(fmt.Errorf("Failed accessing %q in instance %q: %w", path, inst.Name(), err))
	}

	fileStat, ok := stat.Sys().(*sftp.FileStat)
	if !ok {
		return nil, nil, "", nil, response.InternalError(fmt.Errorf("Failed getting file stat for %q", path))
	}

	fileType = "file"
	if stat.Mode().IsDir() {
		fileType = "directory"
	} else if stat.Mode()&os.ModeSymlink == os.ModeSymlink {
		fileType = "symlink"
	}

	// Prepare the response.
	headers = map[string]string{
		"X-LXD-uid":      strconv.FormatUint(uint64(fileStat.UID), 10),
		"X-LXD-gid":      strconv.FormatUint(uint64(fileStat.GID), 10),
		"X-LXD-mode":     fmt.Sprintf("%04o", stat.Mode().Perm()),
		"X-LXD-modified": stat.ModTime().UTC().String(),
		"X-LXD-type":     fileType,
	}

	revert.Success()
	return sftpClient, stat, fileType, headers, nil
}

// swagger:operation GET /1.0/instances/{name}/files instances instance_files_get
//
//	Get a file
//
//	Gets the file content. If it's a directory, a json list of files will be returned instead.
//
//	---
//	produces:
//	  - application/json
//	  - application/octet-stream
//	parameters:
//	  - in: query
//	    name: path
//	    description: Path to the file
//	    type: string
//	    example: default
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	     description: Raw file or directory listing
//	     headers:
//	       X-LXD-uid:
//	         description: File owner UID
//	         schema:
//	           type: integer
//	       X-LXD-gid:
//	         description: File owner GID
//	         schema:
//	           type: integer
//	       X-LXD-mode:
//	         description: Mode mask
//	         schema:
//	           type: integer
//	       X-LXD-modified:
//	         description: Last modified date
//	         schema:
//	           type: string
//	       X-LXD-type:
//	         description: Type of file (file, symlink or directory)
//	         schema:
//	           type: string
//	     content:
//	       application/octet-stream:
//	         schema:
//	           type: string
//	           example: some-text
//	       application/json:
//	         schema:
//	           type: array
//	           items:
//	             type: string
//	           example: |-
//	             [
//	               "/etc",
//	               "/home"
//	             ]
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceFileGet(ctx context.Context, s *state.State, inst instance.Instance, path string) response.Response {
	revert := revert.New()
	defer revert.Fail()

	// Get a SFTP client, stat the file and prepare the common headers.
	client, stat, fileType, headers, resp := instanceFileStat(inst, path)
	if resp != nil {
		return resp
	}

	revert.Add(func() { _ = client.Close() })

	switch fileType {
	case "file":
		// Refuse special files (device nodes, FIFOs, sockets) in containers. The
		// forkfile helper opens them as root in the instance's root filesystem: a
		// device node would reach the matching host device, and a FIFO would block
		// the transfer until another process opened its other end. VMs are served
		// by lxd-agent inside the guest, where devices are the guest's own. HEAD
		// only stats the path, so it still reports these as "file".
		if inst.Type() == instancetype.Container && !stat.Mode().IsRegular() {
			return response.BadRequest(fmt.Errorf("Cannot transfer special file %q in instance %q", path, inst.Name()))
		}

		// Open the file.
		file, err := client.Open(path)
		if err != nil {
			return response.SmartError(err)
		}

		revert.Add(func() { _ = file.Close() })

		// Setup cleanup logic.
		cleanup := revert.Clone()
		revert.Success()

		// Make a file response struct.
		fileName := filepath.Base(path)
		files := make([]response.FileResponseEntry, 1)
		files[0].Identifier = fileName
		files[0].Filename = fileName
		files[0].File = file
		files[0].FileSize = stat.Size()
		files[0].FileModified = stat.ModTime()
		files[0].Cleanup = func() {
			cleanup.Fail()
		}

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFileRetrieved.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.FileResponse(files, headers)
	case "symlink":
		// Find symlink target.
		target, err := client.ReadLink(path)
		if err != nil {
			return response.SmartError(err)
		}

		// If not an absolute symlink, need to mangle to something
		// relative to the source path. This is required because there
		// is no sftp function to get the final target path and RealPath doesn't
		// allow specifying the path to resolve from.
		if !strings.HasPrefix(target, "/") {
			target = filepath.Join(filepath.Dir(path), target)
		}

		// Convert to absolute path.
		target, err = client.RealPath(target)
		if err != nil {
			return response.SmartError(err)
		}

		// Make a file response struct.
		fileName := filepath.Base(path)
		files := make([]response.FileResponseEntry, 1)
		files[0].Identifier = fileName
		files[0].Filename = fileName
		files[0].File = bytes.NewReader([]byte(target))
		files[0].FileModified = time.Now()
		files[0].FileSize = int64(len(target))

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFileRetrieved.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.FileResponse(files, headers)
	case "directory":
		// List the directory.
		entries, err := client.ReadDir(path)
		if err != nil {
			return response.SmartError(err)
		}

		dirEnts := make([]string, 0, len(entries))
		for _, entry := range entries {
			dirEnts = append(dirEnts, entry.Name())
		}

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFileRetrieved.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.SyncResponseHeaders(true, dirEnts, headers)
	}

	return response.InternalError(fmt.Errorf("Bad file type: %s", fileType))
}

// swagger:operation HEAD /1.0/instances/{name}/files instances instance_files_head
//
//	Get metadata for a file
//
//	Gets the file or directory metadata.
//
//	---
//	parameters:
//	  - in: query
//	    name: path
//	    description: Path to the file
//	    type: string
//	    example: default
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	     description: Raw file or directory listing
//	     headers:
//	       X-LXD-uid:
//	         description: File owner UID
//	         schema:
//	           type: integer
//	       X-LXD-gid:
//	         description: File owner GID
//	         schema:
//	           type: integer
//	       X-LXD-mode:
//	         description: Mode mask
//	         schema:
//	           type: integer
//	       X-LXD-modified:
//	         description: Last modified date
//	         schema:
//	           type: string
//	       X-LXD-type:
//	         description: Type of file (file, symlink or directory)
//	         schema:
//	           type: string
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceFileHead(inst instance.Instance, path string) response.Response {
	// Get a SFTP client, stat the file and prepare the common headers.
	client, stat, fileType, headers, resp := instanceFileStat(inst, path)
	if resp != nil {
		return resp
	}

	defer func() { _ = client.Close() }()

	if fileType == "file" {
		headers["Content-Type"] = "application/octet-stream"
		headers["Content-Length"] = strconv.FormatInt(stat.Size(), 10)
	}

	// Return an empty body (per RFC for HEAD).
	return response.ManualResponse(func(w http.ResponseWriter) error {
		// Set the headers.
		for k, v := range headers {
			w.Header().Set(k, v)
		}

		// Flush the connection.
		w.WriteHeader(http.StatusOK)
		return nil
	})
}

// For containers we can only run chown/chgrp if target uid/gid is within uidmap allowed range.
func effectiveFileOwnership(c instance.Container, headers *shared.LXDFileHeaders, fileName string) (uid, gid int64, err error) {
	uid = headers.UID
	gid = headers.GID

	idmapset, err := c.CurrentIdmap()
	if err != nil {
		return 0, 0, err
	}

	if idmapset == nil {
		return uid, gid, nil
	}

	idmapranges, err := idmapset.ValidRanges()
	if err != nil {
		return 0, 0, err
	}

	newUID, newGID := effectiveOwnershipInRanges(idmapranges, uid, gid)

	l := logger.AddContext(logger.Ctx{"project": c.Project().Name, "instance": c.Name(), "file": fileName})
	if newUID != uid {
		l.Info("Requested UID not within idmap range", logger.Ctx{"uid": uid})
	}

	if newGID != gid {
		l.Info("Requested GID not within idmap range", logger.Ctx{"gid": gid})
	}

	return newUID, newGID, nil
}

// effectiveOwnershipInRanges adjusts the given UID and GID against the allowed idmap ranges.
// The idmap can contain multiple non-contiguous UID/GID ranges (e.g. from raw.idmap), so a
// UID/GID is considered valid when it falls within any range of the matching type. An ID that
// matches no range of its type is set to -1, while an ID whose type has no ranges is left as-is.
func effectiveOwnershipInRanges(idmapranges []*idmap.IdRange, uid int64, gid int64) (effectiveUID int64, effectiveGID int64) {
	var hasUIDRange, hasGIDRange, uidValid, gidValid bool
	for _, idmaprange := range idmapranges {
		if idmaprange.Isuid {
			hasUIDRange = true
			if idmaprange.Contains(uid) {
				uidValid = true
			}
		}

		if idmaprange.Isgid {
			hasGIDRange = true
			if idmaprange.Contains(gid) {
				gidValid = true
			}
		}
	}

	if hasUIDRange && !uidValid {
		uid = -1
	}

	if hasGIDRange && !gidValid {
		gid = -1
	}

	return uid, gid
}

// swagger:operation POST /1.0/instances/{name}/files instances instance_files_post
//
//	Create or replace a file
//
//	Creates a new file in the instance.
//
//	---
//	consumes:
//	  - application/octet-stream
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: path
//	    description: Path to the file
//	    type: string
//	    example: default
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	  - in: body
//	    name: raw_file
//	    description: Raw file content
//	  - in: header
//	    name: X-LXD-uid
//	    description: Base 10 32-bit integer for the file owner UID
//	    schema:
//	      type: integer
//	    example: 1000
//	  - in: header
//	    name: X-LXD-gid
//	    description: Base 10 32-bit integer for the file owner GID
//	    schema:
//	      type: integer
//	    example: 1000
//	  - in: header
//	    name: X-LXD-mode
//	    description: Base 10 (no leading `0`) or base 8 (leading `0`) unix permissions bits (other bits are truncated)
//	    schema:
//	      type: integer
//	    example: 0644
//	  - in: header
//	    name: X-LXD-modify-perm
//	    description: Comma-separated list of permissions to set for pre-existing files (0 or more of `uid`, `gid`, `mode`)
//	    schema:
//	      type: integer
//	    example: uid,gid,mode
//	  - in: header
//	    name: X-LXD-type
//	    description: Type of file (file, symlink or directory)
//	    schema:
//	      type: string
//	    example: file
//	  - in: header
//	    name: X-LXD-write
//	    description: Write mode (overwrite or append)
//	    schema:
//	      type: string
//	    example: overwrite
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceFilePost(ctx context.Context, s *state.State, inst instance.Instance, path string, r *http.Request) response.Response {
	// Get a SFTP client.
	client, err := inst.FileSFTP()
	if err != nil {
		return response.InternalError(err)
	}

	defer func() { _ = client.Close() }()

	// Extract file ownership and mode from headers
	headers, err := shared.ParseLXDFileHeaders(r.Header)
	if err != nil {
		return response.BadRequest(err)
	}

	// Check if the file already exists.
	targetStat, err := client.Stat(path)
	exists := err == nil

	switch headers.Type {
	case "file":
		// Refuse to write through an existing special file (device node, FIFO,
		// socket) in a container. The forkfile helper opens it as root in the
		// instance's root filesystem: a device node would reach the matching host
		// device, and a FIFO would block the transfer once its buffer filled. VMs
		// are served by lxd-agent inside the guest, where devices are the guest's
		// own. Stat follows symlinks, so this also covers a symlink pointing at a
		// special file. Symlink and directory pushes never open the target, so they
		// are not checked.
		if inst.Type() == instancetype.Container && exists && !targetStat.Mode().IsRegular() && !targetStat.Mode().IsDir() {
			return response.BadRequest(fmt.Errorf("Cannot transfer special file %q in instance %q", path, inst.Name()))
		}

		fileMode := os.O_RDWR

		if headers.Write == "overwrite" {
			fileMode |= os.O_CREATE | os.O_TRUNC
		}

		// Open/create the file.
		file, err := client.OpenFile(path, fileMode)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed opening %q in instance %q: %w", path, inst.Name(), err))
		}

		defer func() { _ = file.Close() }()

		// Stat the open file to detect special files that may have been swapped
		// in after the path was checked above.
		fileStat, err := file.Stat()
		if err != nil {
			return response.InternalError(err)
		}

		// Seek to the end of the file so appended writes land past the existing
		// content. We cannot rely on os.O_APPEND here: the sftp server writes
		// with WriteAt using client-supplied offsets and treats the append flag
		// as a no-op, so the client's offset must be positioned explicitly.
		_, err = file.Seek(0, io.SeekEnd)
		if err != nil {
			return response.InternalError(err)
		}

		// Transfer the file into the instance, leaving holes for zero-filled blocks
		// so that sparse files do not get fully materialized on disk. Special files
		// cannot be truncated and pseudo-files (procfs, sysfs, cgroupfs) report
		// themselves as regular files without supporting sparse writes, so keep
		// the sequential copy for those.
		if !fileStat.Mode().IsRegular() || isPseudoPath(path) {
			_, err = io.Copy(file, r.Body)
		} else {
			_, err = shared.CopySparse(file, r.Body)
		}

		if err != nil {
			return response.SmartError(err)
		}

		/* backwards-compat: the permissions headers did not modify permissions
		 * for existing files before the `instances_files_modify_permissions`
		 * api extension.
		 */
		if !exists || headers.ModeModifyExisting {
			if headers.Mode >= 0 {
				err = file.Chmod(fs.FileMode(headers.Mode))
				if err != nil {
					return response.SmartError(err)
				}
			}
		}

		// Set file ownership.
		if !exists || headers.UIDModifyExisting || headers.GIDModifyExisting {
			if headers.UID >= 0 || headers.GID >= 0 {
				// For containers, make sure we are not trying to apply IDs outside of the allowed range.
				c, ok := inst.(instance.Container)
				if ok {
					headers.UID, headers.GID, err = effectiveFileOwnership(c, headers, file.Name())
					if err != nil {
						return response.SmartError(err)
					}
				}

				err = file.Chown(int(headers.UID), int(headers.GID))
				if err != nil {
					return response.SmartError(err)
				}
			}
		}

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFilePushed.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.EmptySyncResponse
	case "symlink":
		// Figure out target. Bound the read to prevent a client from making the daemon allocate
		// memory proportional to an arbitrarily large body on this endpoint, which accepts large
		// binary file uploads.
		targetBytes, err := io.ReadAll(shared.MaxBytesReader(r.Body, requestSizeLimit))
		if err != nil {
			return response.SmartError(err)
		}

		target := string(targetBytes)

		// Check if already setup.
		currentTarget, err := client.ReadLink(path)
		if err == nil && currentTarget == target {
			return response.EmptySyncResponse
		}

		// Create the symlink.
		err = client.Symlink(target, path)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed creating symlink %q in instance %q: %w", path, inst.Name(), err))
		}

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFilePushed.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.EmptySyncResponse
	case "directory":
		// Check if it already exists.
		if exists {
			return response.EmptySyncResponse
		}

		// Create the directory.
		err = client.Mkdir(path)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed creating directory %q in instance %q: %w", path, inst.Name(), err))
		}

		// Set file permissions.
		if headers.Mode < 0 {
			// Default mode for directories (sftp doesn't know about umask).
			headers.Mode = 0750
		}

		err = client.Chmod(path, fs.FileMode(headers.Mode))
		if err != nil {
			return response.SmartError(err)
		}

		// Set file ownership.
		if headers.UID >= 0 || headers.GID >= 0 {
			// For containers, make sure we are not trying to apply IDs outside of the allowed range.
			c, ok := inst.(instance.Container)
			if ok {
				headers.UID, headers.GID, err = effectiveFileOwnership(c, headers, path)
				if err != nil {
					return response.SmartError(err)
				}
			}

			err = client.Chown(path, int(headers.UID), int(headers.GID))
			if err != nil {
				return response.SmartError(err)
			}
		}

		s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFilePushed.Event(ctx, inst, logger.Ctx{"path": path}))
		return response.EmptySyncResponse
	}

	return response.BadRequest(fmt.Errorf("Bad file type: %s", headers.Type))
}

// isPseudoPath returns whether path is under procfs or sysfs. Those expose
// regular-looking files that do not support sparse writes.
func isPseudoPath(path string) bool {
	path = filepath.Clean(path)

	return path == "/proc" || strings.HasPrefix(path, "/proc/") ||
		path == "/sys" || strings.HasPrefix(path, "/sys/")
}

// swagger:operation DELETE /1.0/instances/{name}/files instances instance_files_delete
//
//	Delete a file
//
//	Removes the file.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: path
//	    description: Path to the file
//	    type: string
//	    example: default
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    example: default
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func instanceFileDelete(ctx context.Context, s *state.State, inst instance.Instance, path string) response.Response {
	// Get a SFTP client.
	client, err := inst.FileSFTP()
	if err != nil {
		return response.InternalError(err)
	}

	defer func() { _ = client.Close() }()

	// Delete the file.
	err = client.Remove(path)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed removing %q in instance %q: %w", path, inst.Name(), err))
	}

	s.Events.SendLifecycle(inst.Project().Name, lifecycle.InstanceFileDeleted.Event(ctx, inst, logger.Ctx{"path": path}))
	return response.EmptySyncResponse
}
