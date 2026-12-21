package program

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// CodexBase describes the prefix of an ancestor rollout needed by a fork.
// Later turns in the ancestor are unrelated and must stay on the source.
type CodexBase struct {
	ID, Path, RelPath string
	Size              int64
}

// CodexHistory lists the parent prefixes a paginated rollout references,
// nearest first. Older, self-contained forks have no history_base.
func CodexHistory(configDir, id, rollout string) ([]CodexBase, error) {
	sessions := filepath.Join(configDir, "sessions")
	var bases []CodexBase
	err := walkCodexHistory(id, rollout, func(parent string, end int64) (string, error) {
		path, err := findCodexRollout(sessions, parent)
		if err != nil {
			return "", err
		}
		if path == "" {
			return "", fmt.Errorf("missing parent rollout %s for Codex fork %s", parent, id)
		}
		rel, err := relUnder(sessions, path)
		if err != nil {
			return "", err
		}
		bases = append(bases, CodexBase{ID: parent, Path: path, RelPath: filepath.ToSlash(rel), Size: end})
		return path, nil
	})
	return bases, err
}

// walkCodexHistory follows the references in the actual transcripts on
// both export and import. A fork of a fork can depend on several rollouts.
func walkCodexHistory(id, path string, resolve func(string, int64) (string, error)) error {
	seen := map[string]bool{id: true}
	var end int64
	for {
		meta, err := readCodexHeader(path, end)
		if err != nil {
			return fmt.Errorf("reading Codex history for %s: %w", id, err)
		}
		if meta.Payload.ID != "" && meta.Payload.ID != id {
			return fmt.Errorf("Codex rollout for %s names a different thread", id)
		}
		base := meta.Payload.HistoryBase
		if base == nil {
			return nil
		}
		id, end = base.ThreadID, base.End
		if !ValidSessionID(id) || end <= 0 || seen[id] || len(seen) > 64 {
			return fmt.Errorf("invalid Codex history reference to %q", id)
		}
		seen[id] = true
		path, err = resolve(id, end)
		if err != nil {
			return err
		}
	}
}

func readCodexHeader(path string, end int64) (codexHeader, error) {
	var header codexHeader
	f, err := os.Open(path)
	if err != nil {
		return header, err
	}
	defer f.Close()
	if end > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], end-1); err != nil || last[0] != '\n' {
			return header, errors.New("missing or incomplete parent history")
		}
	}
	line, err := bufio.NewReader(io.LimitReader(f, 16<<20)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return header, err
	}
	if err := json.Unmarshal(line, &header); err != nil || header.Type != "session_meta" {
		return header, errors.New("invalid Codex session metadata")
	}
	return header, nil
}

// InstallCodexHistory validates the whole chain before installing parent
// prefixes. A longer local parent is fine as long as the shared part agrees.
// --replace-session applies only to the selected thread, never its parents.
func InstallCodexHistory(configDir, id, rollout string, incoming map[string]CodexBase) error {
	var bases []CodexBase
	err := walkCodexHistory(id, rollout, func(parent string, end int64) (string, error) {
		b, ok := incoming[parent]
		if !ok || b.Size != end {
			return "", fmt.Errorf("missing or incomplete Codex parent %s: update the source daemon and retry", parent)
		}
		bases = append(bases, b)
		return b.Path, nil
	})
	if err != nil {
		return err
	}
	for i := len(bases) - 1; i >= 0; i-- {
		b := bases[i]
		path, err := findCodexRollout(filepath.Join(configDir, "sessions"), b.ID)
		if err != nil {
			return err
		}
		if path != "" {
			local, err := os.Open(path)
			if err != nil {
				return err
			}
			rel, err := compareFiles(b.Path, local)
			local.Close()
			if err != nil {
				return err
			}
			if rel == relPrefix || rel == relIdentical {
				continue
			}
		}
		if _, _, err := InstallCodexSession(configDir, b.RelPath, b.ID, b.Path, false); err != nil {
			return fmt.Errorf("installing Codex parent %s: %w", b.ID, err)
		}
	}
	return nil
}
