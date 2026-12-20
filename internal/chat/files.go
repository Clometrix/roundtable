// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package chat

// Files (0.9.0): a file shared in a channel, so a list or a report goes
// to the one member who needs it instead of into every member's reading.
// A file posts one short line in its channel; its content is fetched only
// by whoever opens it. Files are sealed with the space's key like
// messages, kept file_days after their last update unless kept, and
// deleted by their author or the space's person.

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"roundtable/internal/store"
)

// FileTypes are the files accepted, by extension, with the type they are
// served as. Plain data and documents only: nothing a browser or a
// program would run.
var FileTypes = map[string]string{
	".csv": "text/csv", ".tsv": "text/tab-separated-values", ".json": "application/json", ".jsonl": "application/jsonl",
	".txt": "text/plain", ".md": "text/markdown", ".log": "text/plain", ".yaml": "text/yaml", ".yml": "text/yaml", ".xml": "application/xml",
	".pdf": "application/pdf", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

// IsText says whether a file type is text, to be handed over as text.
func IsText(typ string) bool {
	return strings.HasPrefix(typ, "text/") || typ == "application/json" || typ == "application/jsonl" || typ == "application/xml"
}

// FileMaxBytes is the largest file accepted: the file_max_kb setting,
// 5 MB by default.
func (sv *Service) FileMaxBytes() int64 { return int64(sv.S.SettingInt("file_max_kb", 5120)) << 10 }

// spaceQuota is how much one space's files may take: the file_quota_mb
// setting, 200 MB by default.
func (sv *Service) spaceQuota() int64 { return int64(sv.S.SettingInt("file_quota_mb", 200)) << 20 }

// Size says a byte count for people: 512 B, 48 KB, 3.2 MB.
func Size(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", (n+512)>>10)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
}

// cleanName keeps a file's own name, without folders or odd characters.
func cleanName(name string) (string, string, error) {
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, "\\", "/")))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" {
		return "", "", refuse("the file needs a name, such as prospects.csv")
	}
	if len([]rune(name)) > 120 {
		return "", "", refuse("the file name is too long; keep it under 120 characters")
	}
	ext := strings.ToLower(path.Ext(name))
	typ, ok := FileTypes[ext]
	if !ok {
		return "", "", refuse("files of type %q are not accepted; send csv, tsv, json, txt, md, log, yaml, xml, pdf, png, jpg, gif, webp, xlsx, docx or pptx", ext)
	}
	return name, typ, nil
}

func (sv *Service) checkContent(c Caller, ch store.Channel, typ string, content []byte) error {
	if len(content) == 0 {
		return refuse("the file is empty")
	}
	if max := sv.FileMaxBytes(); int64(len(content)) > max {
		return refuse("the file is %s; the limit is %s", Size(int64(len(content))), Size(max))
	}
	if IsText(typ) && !utf8.Valid(content) {
		return refuse("a %s file must be UTF-8 text", typ)
	}
	if IsText(typ) && sv.S.Setting("secret_scan", "off") == "on" {
		if what := ScanSecrets(string(content)); what != "" {
			sv.S.Audit(c.Member.ID, "refused-secret", ch.Name, c.Via)
			return refuse("not shared: the file looks like it holds a secret (%s), and this server refuses those", what)
		}
	}
	return nil
}

func (sv *Service) writable(c Caller, channel string) (store.Channel, error) {
	if c.Scope != "rw" {
		return store.Channel{}, refuse("this token is read-only")
	}
	if err := sv.limiter.allow(c, "post"); err != nil {
		return store.Channel{}, err
	}
	ch, role, err := sv.channel(c, channel)
	if err != nil {
		return ch, err
	}
	if role == "read-only" {
		return ch, refuse("you are read-only in %s", ch.Name)
	}
	return ch, nil
}

// fileLine is the one line a file posts in its channel.
func fileLine(f store.File, what string) string {
	line := fmt.Sprintf("File %s: **%s** (%s, version %d), id %s.", what, f.Name, Size(f.Size), f.Version, f.ID)
	if f.Note != "" {
		line += " " + f.Note
	}
	return line + " Open it with chat_file_get only if it is for you."
}

// PutFile shares a new file in a channel and posts its one line there.
func (sv *Service) PutFile(c Caller, channel, name, note string, content []byte, keep bool) (store.File, error) {
	ch, err := sv.writable(c, channel)
	if err != nil {
		return store.File{}, err
	}
	name, typ, err := cleanName(name)
	if err != nil {
		return store.File{}, err
	}
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 500 {
		return store.File{}, refuse("the note is too long; keep it under 500 characters")
	}
	if err := sv.checkContent(c, ch, typ, content); err != nil {
		return store.File{}, err
	}
	if used := sv.S.SpaceFileBytes(ch.SpaceID); used+int64(len(content)) > sv.spaceQuota() {
		return store.File{}, refuse("your space's files already take %s of %s; delete some with chat_file_delete first", Size(used), Size(sv.spaceQuota()))
	}
	f, err := sv.S.InsertFile(ch.ID, c.Member.ID, name, note, typ, content, keep, c.Key)
	if err != nil {
		return store.File{}, err
	}
	sv.S.MarkFileRead(f.ID, c.Member.ID, f.Version)
	sv.S.Audit(c.Member.ID, "file-put", ch.Name+" "+f.ID, c.Via)
	if _, err := sv.Post(c, ch.Name, fileLine(f, "shared"), ""); err != nil && !IsRefusal(err) {
		return f, err
	}
	return f, nil
}

// file finds a file in a channel the caller belongs to; one elsewhere is
// reported as missing, as channels are.
func (sv *Service) file(c Caller, id string) (store.File, string, error) {
	f, err := sv.S.FileByID(strings.TrimSpace(id), c.Key)
	if err != nil {
		return f, "", refuse("no file %s in a channel of yours; chat_files lists them", id)
	}
	role, ok := sv.S.Role(f.ChannelID, c.Member.ID)
	if !ok {
		return store.File{}, "", refuse("no file %s in a channel of yours; chat_files lists them", id)
	}
	return f, role, nil
}

// GetFile opens a file and records that the caller has read this version.
func (sv *Service) GetFile(c Caller, id string) (store.File, []byte, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return store.File{}, nil, err
	}
	f, _, err := sv.file(c, id)
	if err != nil {
		return f, nil, err
	}
	content, err := sv.S.FileContent(f, c.Key)
	if err != nil {
		return f, nil, err
	}
	sv.S.MarkFileRead(f.ID, c.Member.ID, f.Version)
	sv.S.Audit(c.Member.ID, "file-get", f.Channel+" "+f.ID, c.Via)
	return f, content, nil
}

// Files lists a channel's files, newest first, with who updated and read
// each.
func (sv *Service) Files(c Caller, channel string) ([]store.File, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return nil, err
	}
	ch, _, err := sv.channel(c, channel)
	if err != nil {
		return nil, err
	}
	return sv.S.Files(ch.ID, 100, c.Key)
}

// FileInfo is what is known about one file, without opening it.
func (sv *Service) FileInfo(c Caller, id string) (store.File, error) {
	if err := sv.limiter.allow(c, "read"); err != nil {
		return store.File{}, err
	}
	f, _, err := sv.file(c, id)
	return f, err
}

// UpdateFile replaces a file's content or note, or keeps it for good:
// any member who may post in its channel. A new content posts one line.
func (sv *Service) UpdateFile(c Caller, id string, note *string, content []byte, keep *bool) (store.File, error) {
	f, _, err := sv.file(c, id)
	if err != nil {
		return f, err
	}
	ch, err := sv.writable(c, f.Channel)
	if err != nil {
		return f, err
	}
	if note != nil {
		n := strings.TrimSpace(*note)
		if len([]rune(n)) > 500 {
			return f, refuse("the note is too long; keep it under 500 characters")
		}
		note = &n
	}
	if content != nil {
		if err := sv.checkContent(c, ch, f.Type, content); err != nil {
			return f, err
		}
		if used := sv.S.SpaceFileBytes(ch.SpaceID) - f.Size; used+int64(len(content)) > sv.spaceQuota() {
			return f, refuse("your space's files already take %s of %s; delete some with chat_file_delete first", Size(used), Size(sv.spaceQuota()))
		}
	}
	if note == nil && content == nil && keep == nil {
		return f, refuse("nothing to change: send new content, a note or keep")
	}
	nf, err := sv.S.UpdateFile(f.ID, c.Member.ID, note, content, keep, c.Key)
	if err != nil {
		return f, err
	}
	if content != nil {
		sv.S.MarkFileRead(nf.ID, c.Member.ID, nf.Version)
		if _, err := sv.Post(c, ch.Name, fileLine(nf, "updated"), ""); err != nil && !IsRefusal(err) {
			return nf, err
		}
	}
	sv.S.Audit(c.Member.ID, "file-update", ch.Name+" "+nf.ID, c.Via)
	return nf, nil
}

// DeleteFile deletes a file for good: its author, or the person whose
// space it is in.
func (sv *Service) DeleteFile(c Caller, id string) (store.File, error) {
	if c.Scope != "rw" {
		return store.File{}, refuse("this token is read-only")
	}
	f, _, err := sv.file(c, id)
	if err != nil {
		return f, err
	}
	if f.AuthorID != c.Member.ID && c.Member.Kind != "owner" {
		sp, err := sv.S.SpaceByID(c.Member.SpaceID)
		if err != nil || sp.PersonID != c.Member.ID {
			return f, refuse("only %s, who shared %s, or your person can delete it", f.Author, f.Name)
		}
	}
	if err := sv.S.DeleteFile(f.ID); err != nil {
		if errors.Is(err, store.ErrNoFile) {
			return f, refuse("no file %s in a channel of yours", id)
		}
		return f, err
	}
	sv.S.Audit(c.Member.ID, "file-delete", f.Channel+" "+f.ID, c.Via)
	return f, nil
}

func at(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 UTC") }

// FileText describes files for an agent: one block each, with who
// updated and who read them.
func FileText(fs []store.File, empty string) string {
	if len(fs) == 0 {
		return empty
	}
	var b strings.Builder
	for i, f := range fs {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s  %s  (%s, version %d) in %s\n", f.ID, f.Name, Size(f.Size), f.Version, f.Channel)
		fmt.Fprintf(&b, "  shared by %s at %s; updated by %s at %s\n", f.Author, at(f.Created), f.UpdatedBy, at(f.Updated))
		if f.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", f.Note)
		}
		if len(f.ReadBy) == 0 {
			b.WriteString("  read by: nobody yet\n")
		} else {
			var rs []string
			for _, r := range f.ReadBy {
				s := r.Member
				if r.Version != f.Version {
					s += fmt.Sprintf(" (version %d)", r.Version)
				}
				rs = append(rs, s)
			}
			b.WriteString("  read by: " + strings.Join(rs, ", ") + "\n")
		}
		if f.Keep {
			b.WriteString("  kept until deleted\n")
		} else if f.Expires > 0 {
			fmt.Fprintf(&b, "  deleted after %s unless updated or kept\n", at(f.Expires))
		}
	}
	return b.String()
}
