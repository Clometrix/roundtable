// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// cmdFiles is files at the terminal (0.9.0): a person's own space's files,
// and the server's totals.
func cmdFiles(st *store.Store, sv *chat.Service, c chat.Caller, a args) error {
	switch a.word(1) {
	case "usage":
		n, b := st.FileTotals()
		fmt.Printf("%d files, %s. Each is deleted %d days after its last update unless kept (file_days); one file may be up to %s (file_max_kb), a space's files up to %d MB (file_quota_mb).\n",
			n, chat.Size(b), st.FileDays(), chat.Size(sv.FileMaxBytes()), st.SettingInt("file_quota_mb", 200))
		return nil
	case "put":
		path := a.word(3)
		if path == "" {
			return errors.New("say which file: roundtable files put #NAME FILE")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := sv.PutFile(c, a.word(2), filepath.Base(path), a.get("note", ""), b, a.has("keep"))
		if err != nil {
			return err
		}
		fmt.Printf("Shared %s in %s (%s), id %s.\n", f.Name, f.Channel, chat.Size(f.Size), f.ID)
		return nil
	case "get":
		to := a.get("to", "")
		if to == "" {
			return errors.New("say where: --to FILE")
		}
		f, content, err := sv.GetFile(c, a.word(2))
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, content, 0o600); err != nil {
			return err
		}
		fmt.Printf("Wrote %s (%s, version %d).\n", to, f.Name, f.Version)
		return nil
	case "delete":
		f, err := sv.DeleteFile(c, a.word(2))
		if err != nil {
			return err
		}
		fmt.Printf("Deleted %s.\n", f.Name)
		return nil
	case "":
		return errors.New("say which channel: roundtable files #NAME")
	}
	fs, err := sv.Files(c, a.word(1))
	if err != nil {
		return err
	}
	fmt.Print(chat.FileText(fs, "No files there.\n"))
	return nil
}
