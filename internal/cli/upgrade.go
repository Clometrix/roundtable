// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"roundtable/internal/chat"
	"roundtable/internal/store"
)

// Releases is where `roundtable upgrade` looks for new versions.
const Releases = "https://api.github.com/repos/Clometrix/roundtable/releases/latest"

// cmdUpgrade replaces this program with a newer release and restarts the
// service. The release is the same tar.gz the installer comes in: from
// GitHub's latest release, or a file given with --from. The program for
// this machine is checked against the release's SHA256SUMS, run once to
// see that it works, then swapped in; the old one is kept beside it as
// roundtable.old. Data, key and settings are untouched; any database change
// runs when the new version starts.
func cmdUpgrade(a args) error {
	if os.Geteuid() != 0 {
		return errors.New("run it as root: it replaces the program and restarts the service")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	self, _ = filepath.EvalSymlinks(self)

	// --clean removes the program kept from the last upgrade, once the new
	// one has proved itself (0.8.5). Only one is ever kept, replaced at each
	// upgrade, so there is nothing else to clean.
	if a.has("clean") {
		old := self + ".old"
		if _, err := os.Stat(old); err != nil {
			fmt.Println("No old program to remove.")
			return nil
		}
		if err := os.Remove(old); err != nil {
			return err
		}
		fmt.Printf("Removed %s. With it goes the way back to the version before.\n", old)
		return nil
	}

	// --rollback swaps the program kept from the last upgrade back in
	if a.has("rollback") {
		return rollback(self)
	}

	var archive string
	to := strings.TrimPrefix(a.get("to", ""), "v")
	if from := a.get("from", ""); from != "" {
		archive = from
	} else if to != "" {
		// --to fetches one release, older or newer, by its number (0.8.7)
		if k := legacySchema(to); k >= 0 && k < store.SchemaVersion() {
			return fmt.Errorf("Roundtable %s does not know this database (it knows version %d, the database is at %d), so going back to it could damage your data. Restore a backup taken before the upgrade if you must go back", to, k, store.SchemaVersion())
		}
		url, err := releaseByTag("v"+to, os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			return err
		}
		fmt.Printf("Downloading Roundtable %s...\n", to)
		archive, err = download(url, os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			return err
		}
		defer os.Remove(archive)
	} else {
		tag, url, err := latestRelease(os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			return err
		}
		if !newer(tag, chat.Version) && !a.has("force") {
			fmt.Printf("Roundtable %s is the newest release. Nothing to do.\n", chat.Version)
			return nil
		}
		if a.has("check") {
			fmt.Printf("Roundtable %s is out (this server runs %s). Upgrade with: roundtable upgrade\n", strings.TrimPrefix(tag, "v"), chat.Version)
			return nil
		}
		fmt.Printf("Downloading Roundtable %s...\n", strings.TrimPrefix(tag, "v"))
		archive, err = download(url, os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			return err
		}
		defer os.Remove(archive)
	}

	want := "roundtable-linux-" + runtime.GOARCH
	bin, sums, err := unpack(archive, want)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(bin)
	if sums[want] == "" {
		return fmt.Errorf("the release has no checksum for %s", want)
	}
	if sums[want] != hex.EncodeToString(sum[:]) {
		return errors.New("checksum does not match: the download is damaged or not a real release. Nothing was changed")
	}

	next := self + ".new"
	if err := os.WriteFile(next, bin, 0o755); err != nil {
		return err
	}
	out, err := exec.Command(next, "version").Output()
	if err != nil || !strings.HasPrefix(string(out), "Roundtable ") {
		os.Remove(next)
		return errors.New("the new program does not run on this machine. Nothing was changed")
	}
	version := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(string(out), "\n", 2)[0], "Roundtable "))
	if k := schemaOf(next, version); k >= 0 && k < store.SchemaVersion() {
		os.Remove(next)
		return fmt.Errorf("Roundtable %s does not know this database (it knows version %d, the database is at %d), so it was not put in place. Nothing was changed", version, k, store.SchemaVersion())
	}

	old := self + ".old"
	os.Remove(old)
	if err := os.Link(self, old); err != nil {
		// No hard links here: copy instead.
		if b, err := os.ReadFile(self); err == nil {
			os.WriteFile(old, b, 0o755)
		}
	}
	if err := os.Rename(next, self); err != nil {
		os.Remove(next)
		return fmt.Errorf("could not put the new program in place: %w", err)
	}
	fmt.Printf("Roundtable %s is in place (%s). The old program is kept as %s.\n", version, self, old)

	if _, err := exec.LookPath("systemctl"); err == nil {
		if err := exec.Command("systemctl", "restart", "roundtable").Run(); err != nil {
			fmt.Println("Restart it yourself: systemctl restart roundtable")
			return nil
		}
		time.Sleep(2 * time.Second)
		if exec.Command("systemctl", "is-active", "--quiet", "roundtable").Run() != nil {
			fmt.Printf("The service did not come back up. See journalctl -u roundtable -n 50. To go back: mv %s %s && systemctl restart roundtable\n", old, self)
			return errors.New("service not running after the upgrade")
		}
		fmt.Println("Service restarted and running.")
		offerClean(old)
	} else {
		fmt.Println("Restart the server for it to take effect.")
	}
	return nil
}

// latestRelease asks GitHub for the newest release's tag and its Linux archive.
func latestRelease(token string) (string, string, error) {
	req, _ := http.NewRequest(http.MethodGet, Releases, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Roundtable/"+chat.Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", "", fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", "", errors.New("no release found. While the repository is private, set GITHUB_TOKEN to a token that can read it, or copy a release up and use --from FILE")
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", "", err
	}
	for _, as := range rel.Assets {
		if strings.HasSuffix(as.Name, "-linux.tar.gz") {
			return rel.Tag, as.URL, nil
		}
	}
	return "", "", fmt.Errorf("release %s has no Linux archive", rel.Tag)
}

// download saves a release asset to a temporary file.
func download(url, token string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "Roundtable/"+chat.Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download answered %d", resp.StatusCode)
	}
	f, err := os.CreateTemp("", "roundtable-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, io.LimitReader(resp.Body, 200<<20)); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// unpack reads the program for this machine and the checksums out of a release archive.
func unpack(path, want string) ([]byte, map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, errors.New("not a release archive (.tar.gz)")
	}
	tr := tar.NewReader(gz)
	var bin []byte
	sums := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, errors.New("the archive is damaged")
		}
		switch filepath.Base(h.Name) {
		case want:
			if bin, err = io.ReadAll(io.LimitReader(tr, 100<<20)); err != nil {
				return nil, nil, err
			}
		case "SHA256SUMS":
			sc := bufio.NewScanner(tr)
			for sc.Scan() {
				f := strings.Fields(sc.Text())
				if len(f) == 2 {
					sums[strings.TrimPrefix(f[1], "*")] = f[0]
				}
			}
		}
	}
	if bin == nil {
		return nil, nil, fmt.Errorf("the archive has no %s", want)
	}
	return bin, sums, nil
}

// newer says whether version tag a is later than b (both like 0.1.2 or v0.1.2).
func newer(a, b string) bool {
	pa, pb := parts(a), parts(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parts(v string) [3]int {
	var out [3]int
	v = strings.TrimPrefix(strings.SplitN(v, "-", 2)[0], "v")
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

// offerClean asks, once the new version is up and running, whether to remove
// the old program kept beside it (0.8.6, Randy: ask after the upgrade). No is
// the answer when nobody is at the terminal or Enter is pressed, since the
// old program is the way back; roundtable upgrade --clean removes it later.
func offerClean(old string) {
	if !isTerminal(os.Stdin) {
		return
	}
	fmt.Print("Remove the old program now? It is the way back if this version misbehaves. [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.TrimSpace(strings.ToLower(line)) {
	case "y", "yes":
		if err := os.Remove(old); err != nil {
			fmt.Println("Could not remove it:", err)
			return
		}
		fmt.Printf("Removed %s.\n", old)
	default:
		fmt.Println("Kept. roundtable upgrade --clean removes it later.")
	}
}

// rollback swaps roundtable.old back in and keeps the program it replaces as
// roundtable.old, so going back can itself be undone (0.8.7). It refuses
// when the kept program does not know the database this one has changed.
func rollback(self string) error {
	old := self + ".old"
	if _, err := os.Stat(old); err != nil {
		return errors.New("there is no old program to go back to (it was removed, or there has been no upgrade). roundtable upgrade --to X.Y.Z fetches a given release")
	}
	out, err := exec.Command(old, "version").Output()
	if err != nil || !strings.HasPrefix(string(out), "Roundtable ") {
		return errors.New("the old program does not run. Nothing was changed")
	}
	version := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(string(out), "\n", 2)[0], "Roundtable "))
	if k := schemaOf(old, version); k >= 0 && k < store.SchemaVersion() {
		return fmt.Errorf("Roundtable %s does not know this database (it knows version %d, the database is at %d), so going back could damage your data. Nothing was changed. Restore a backup taken before the upgrade if you must go back", version, k, store.SchemaVersion())
	}

	swap := self + ".swap"
	os.Remove(swap)
	if err := os.Rename(self, swap); err != nil {
		return err
	}
	if err := os.Rename(old, self); err != nil {
		os.Rename(swap, self)
		return fmt.Errorf("could not put the old program back: %w", err)
	}
	os.Rename(swap, old)
	fmt.Printf("Back on Roundtable %s. The version you left is kept as %s; roundtable upgrade --rollback swaps it back.\n", version, old)

	if _, err := exec.LookPath("systemctl"); err == nil {
		if err := exec.Command("systemctl", "restart", "roundtable").Run(); err != nil {
			fmt.Println("Restart it yourself: systemctl restart roundtable")
			return nil
		}
		time.Sleep(2 * time.Second)
		if exec.Command("systemctl", "is-active", "--quiet", "roundtable").Run() != nil {
			fmt.Println("The service did not come back up. See journalctl -u roundtable -n 50. roundtable upgrade --rollback swaps the newer version back.")
			return errors.New("service not running after going back")
		}
		fmt.Println("Service restarted and running.")
	}
	return nil
}

// schemaOf is the database version a program knows: asked of the program
// itself (0.8.7 on), else from the releases before it could say, else -1
// when it cannot be told.
func schemaOf(bin, version string) int {
	if out, err := exec.Command(bin, "version", "--schema").Output(); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil {
			return n
		}
	}
	return legacySchema(version)
}

// legacySchema is the database version each release before 0.8.7 knew, read
// off their code: 2 before 0.4.0, 3 from 0.4.0, 4 from 0.7.0. -1 for 0.8.7
// and later, which say it themselves.
func legacySchema(version string) int {
	switch {
	case !newer("0.8.7", version):
		return -1
	case newer("0.4.0", version):
		return 2
	case newer("0.7.0", version):
		return 3
	default:
		return 4
	}
}

// releaseByTag finds a given release's Linux archive.
func releaseByTag(tag, token string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, strings.TrimSuffix(Releases, "latest")+"tags/"+tag, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Roundtable/"+chat.Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("there is no release %s", tag)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	var rel struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	for _, as := range rel.Assets {
		if strings.HasSuffix(as.Name, "-linux.tar.gz") {
			return as.URL, nil
		}
	}
	return "", fmt.Errorf("release %s has no Linux archive", tag)
}
