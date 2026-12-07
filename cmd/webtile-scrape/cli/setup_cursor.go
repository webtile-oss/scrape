package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// cursorBackupLayout formats the time in a backup name. UTC keeps the names sortable and free of local time zones.
const cursorBackupLayout = "20060102T150405Z"

// cursorUTF8BOM is the byte order mark that some editors write at the start of a JSON file.
var cursorUTF8BOM = []byte("\xef\xbb\xbf")

// cursorMCPFile is the Cursor MCP configuration file that Grok Build reads when the grok command is not installed.
// setup keeps every key it does not own: it reads the document, sets or removes mcpServers["webtile-scrape"], and writes the
// document back after copying the old file to a backup. path is the file itself: a symlink is resolved to its target.
type cursorMCPFile struct {
	path   string
	raw    []byte
	exists bool
	mode   fs.FileMode
	doc    map[string]any
}

// resolveCursorPath returns the file that path names. A symlink is followed to its target, so that setup writes the
// target and keeps the link. A link that cannot be followed is an error: writing through it would create a file the
// user did not point to, and replacing the link would break it.
func resolveCursorPath(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return path, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s is a symlink that cannot be followed (%w); fix the link, setup changed nothing", path, err)
	}
	return target, nil
}

// loadCursorMCP reads the file that path names, following a symlink. A missing file loads as an empty document with mode
// 0600. A file that is not one JSON object is an error, so that setup never rewrites a file it cannot read.
func loadCursorMCP(path string) (cursorMCPFile, error) {
	target, err := resolveCursorPath(path)
	if err != nil {
		return cursorMCPFile{}, err
	}
	file := cursorMCPFile{path: target, mode: 0o600}
	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		file.doc = map[string]any{}
		return file, nil
	}
	if err != nil {
		return cursorMCPFile{}, err
	}
	if !info.Mode().IsRegular() {
		return cursorMCPFile{}, fmt.Errorf("%s is not a regular file", target)
	}
	raw, err := os.ReadFile(target) //nolint:gosec // G304: target is the user's own Cursor configuration under the home directory.
	if err != nil {
		return cursorMCPFile{}, err
	}
	doc, err := decodeCursorMCP(raw)
	if err != nil {
		return cursorMCPFile{}, fmt.Errorf("%s is not a JSON object (%w); fix or remove it, setup changed nothing", target, err)
	}
	file.raw = raw
	file.exists = true
	file.mode = info.Mode().Perm()
	file.doc = doc
	return file, nil
}

// decodeCursorMCP parses one JSON object. Numbers keep their exact text, so a value round-trips unchanged. Empty or
// whitespace-only input is an empty object.
func decodeCursorMCP(raw []byte) (map[string]any, error) {
	data := bytes.TrimPrefix(raw, cursorUTF8BOM)
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data follows the JSON object")
	}
	if doc == nil {
		return nil, errors.New("the value is null")
	}
	return doc, nil
}

// encodeCursorMCP formats doc as indented JSON with a trailing newline. HTML characters stay unescaped, so that values
// such as URLs with ampersands keep their text.
func encodeCursorMCP(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// servers returns the mcpServers object of the document, or an empty object when the document has none. It is an error
// when mcpServers is present but is not an object.
func (f cursorMCPFile) servers() (map[string]any, error) {
	raw, ok := f.doc["mcpServers"]
	if !ok {
		return map[string]any{}, nil
	}
	servers, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: mcpServers is not a JSON object; setup changed nothing", f.path)
	}
	return servers, nil
}

// registered reports whether mcpServers already has the Webtile Scrape server, under any command.
func (f cursorMCPFile) registered() (bool, error) {
	servers, err := f.servers()
	if err != nil {
		return false, err
	}
	_, ok := servers[setupServerName]
	return ok, nil
}

// withServer returns the file with mcpServers["webtile-scrape"] set to entry, or removed when entry is nil.
func (f cursorMCPFile) withServer(entry map[string]any) (cursorMCPFile, error) {
	servers, err := f.servers()
	if err != nil {
		return cursorMCPFile{}, err
	}
	if entry == nil {
		delete(servers, setupServerName)
	} else {
		servers[setupServerName] = entry
	}
	f.doc["mcpServers"] = servers
	return f, nil
}

// save writes the document to the file. An existing file is first copied, byte for byte, to a backup next to it, and
// then the new content replaces the file through a temporary file in the same directory. It returns the backup path, or
// "" for a file that did not exist.
func (f cursorMCPFile) save(now time.Time) (string, error) {
	data, err := encodeCursorMCP(f.doc)
	if err != nil {
		return "", err
	}
	backup := ""
	if f.exists {
		backup = cursorBackupPath(f.path, now)
		if err := writeBackupFile(backup, f.raw, f.mode); err != nil {
			return "", fmt.Errorf("backup %s: %w", backup, err)
		}
	}
	if err := replaceFile(f.path, data, f.mode); err != nil {
		return backup, err
	}
	return backup, nil
}

// cursorBackupPath returns the name of the backup that save writes before it replaces path.
func cursorBackupPath(path string, now time.Time) string {
	return path + ".webtile-scrape-backup-" + now.UTC().Format(cursorBackupLayout)
}

// cursorEntry returns the mcpServers["webtile-scrape"] entry for the server command.
func cursorEntry(command string) map[string]any {
	return map[string]any{"command": command, "args": []any{setupMCPArg}}
}

// writeBackupFile creates path with data and perm, and fails when path already exists, so a backup is never overwritten.
func writeBackupFile(path string, data []byte, perm fs.FileMode) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm) //nolint:gosec // G304: path is a backup beside the user's own Cursor configuration, created exclusively.
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		return err
	}
	return fh.Close()
}

// replaceFile replaces path with data through a temporary file in the same directory, so a failed write leaves the old
// file in place.
func replaceFile(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".webtile-scrape-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
