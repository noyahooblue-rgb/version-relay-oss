package main

// vrstress trashrace (rc5 batch 3c, design-rc5-field-fixes §2.2(1),
// §2.3-10/11): delete never-sealed versions while an administrator
// keeps emptying the trash, and kill the service several times in the
// middle. The trash may only lose a session after its pre-delete
// capture is done, so at the end every deleted version has a live
// pre_delete snapshot, the trash empties completely, no registration
// is left and diff-fsck is clean.

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/vrdb"
)

func adminLogin(base, user, pw string) (*client, error) {
	jar, _ := cookiejar.New(nil)
	c := &client{base: base, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	form := url.Values{"username": {user}, "password": {pw}, "next": {"/browse/"}}
	if st, _, err := c.do("POST", "/login", []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); err != nil || st >= 400 {
		return nil, fmt.Errorf("login: %d %v", st, err)
	}
	_, page, err := c.do("GET", "/browse/", nil, nil)
	if err != nil {
		return nil, err
	}
	m := regexp.MustCompile(`csrf:\s*"([^"]+)"`).FindSubmatch(page)
	if m == nil {
		return nil, errors.New("no CSRF token")
	}
	c.csrf = string(m[1])
	return c, nil
}

func (c *client) deleteVersion(rel string) error {
	st, b, err := c.api("/api/delete/prepare", map[string]string{"path": rel})
	if err != nil || st != 200 {
		return fmt.Errorf("prepare %s: %d %v %s", rel, st, err, b)
	}
	var p struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(b, &p)
	st, b, err = c.api("/api/delete", map[string]string{"path": rel, "token": p.Token, "confirm_name": filepath.Base(rel), "reason": "vrstress trashrace"})
	if err != nil || st != 200 {
		return fmt.Errorf("delete %s: %d %v %s", rel, st, err, b)
	}
	return nil
}

func trashRace(args []string) error {
	fs := flag.NewFlagSet("trashrace", flag.ExitOnError)
	exe := fs.String("exe", "", "version-relay exe")
	work := fs.String("work", "", "scratch directory (wiped)")
	ip := fs.String("ip", "", "non-loopback IPv4 of this machine")
	port := fs.Int("port", 18764, "listen port")
	nVer := fs.Int("versions", 24, "never-sealed versions to delete")
	kills := fs.Int("kills", 3, "kills while captures are pending")
	_ = fs.Parse(args)
	if *exe == "" || *work == "" || *ip == "" {
		return errors.New("-exe, -work and -ip are required")
	}
	if err := removeAll(*work); err != nil {
		return err
	}
	base := fmt.Sprintf("http://%s:%d", *ip, *port)
	cfg, err := writeConfig(*work, fmt.Sprintf("%s:%d", *ip, *port))
	if err != nil {
		return err
	}
	data := filepath.Join(*work, "data")
	var rels []string
	for i := 0; i < *nVer; i++ {
		rel := fmt.Sprintf("DEMO-PROJ/DEMO-T%02d/正式版本/DEMO-G-APP_V01.1Y_B44.01", i) // rc6: only 正式版本 are captured before delete
		dir := filepath.Join(*work, "root", filepath.FromSlash(rel))
		_ = os.MkdirAll(dir, 0o755)
		for f := 0; f < 4; f++ {
			b := make([]byte, 1<<20)
			_, _ = rand.Read(b)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part%d.bin", f)), b, 0o644); err != nil {
				return err
			}
		}
		rels = append(rels, rel)
	}
	pwBytes := make([]byte, 12)
	_, _ = rand.Read(pwBytes)
	pw := fmt.Sprintf("Stress-%x-Aa1!", pwBytes)
	for _, a := range [][]string{
		{"useradd", "-config", cfg, "--password-stdin", "stressadmin"},
		{"user", "role", "-config", cfg, "stressadmin", "admin"},
		{"user", "ip", "add", "-config", cfg, "stressadmin", *ip},
	} {
		cmd := exec.Command(*exe, a...)
		cmd.Stdin = strings.NewReader(pw + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %v\n%s", a, err, out)
		}
	}
	pendingDir := filepath.Join(data, "diff", "pending_capture")
	pending := func() int {
		m, _ := filepath.Glob(filepath.Join(pendingDir, "*.json"))
		return len(m)
	}
	var busySeen, killsMid atomic.Int64
	per := (*nVer + *kills) / (*kills + 1)
	next := 0
	for round := 0; round <= *kills; round++ {
		srv, err := startServe(*exe, cfg, filepath.Join(*work, fmt.Sprintf("serve-%d.log", round)))
		if err != nil {
			return err
		}
		if err := waitHealth(base, 60*time.Second); err != nil {
			kill(srv)
			return err
		}
		c, err := adminLogin(base, "stressadmin", pw)
		if err != nil {
			kill(srv)
			return err
		}
		last := round == *kills
		end := next + per
		if last || end > len(rels) {
			end = len(rels)
		}
		var stop atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { // the administrator keeps emptying the trash
			defer wg.Done()
			for !stop.Load() {
				st, b, err := c.api("/api/trash/empty", map[string]string{"confirm": "删除"})
				if err == nil && st == 200 {
					var r struct {
						Busy int `json:"busy"`
					}
					_ = json.Unmarshal(b, &r)
					busySeen.Add(int64(r.Busy))
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		var derr error
		var dmu sync.Mutex
		var dwg sync.WaitGroup
		for _, rel := range rels[next:end] {
			if !exists(filepath.Join(*work, "root", filepath.FromSlash(rel))) {
				continue
			}
			dwg.Add(1)
			go func(rel string) {
				defer dwg.Done()
				if err := c.deleteVersion(rel); err != nil {
					dmu.Lock()
					derr = err
					dmu.Unlock()
				}
			}(rel)
		}
		dwg.Wait()
		next = end
		if derr != nil {
			stop.Store(true)
			wg.Wait()
			kill(srv)
			return derr
		}
		if !last {
			time.Sleep(randDur(150 * time.Millisecond))
			p := pending()
			kill(srv)
			stop.Store(true)
			wg.Wait()
			if p > 0 {
				killsMid.Add(1)
			}
			fmt.Printf("round %d: deleted up to %d, killed with %d capture(s) pending\n", round, end, p)
			continue
		}
		// Last round: a version a kill left in the root (killed between
		// registration and move) is deleted again here.
		for _, rel := range rels {
			if exists(filepath.Join(*work, "root", filepath.FromSlash(rel))) {
				if err := c.deleteVersion(rel); err != nil {
					stop.Store(true)
					wg.Wait()
					kill(srv)
					return err
				}
			}
		}
		deadline := time.Now().Add(4 * time.Minute)
		for pending() > 0 && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		stop.Store(true)
		wg.Wait()
		st, b, err := c.api("/api/trash/empty", map[string]string{"confirm": "删除"})
		kill(srv)
		if err != nil || st != 200 {
			return fmt.Errorf("final empty: %d %v %s", st, err, b)
		}
		if p := pending(); p > 0 {
			return fmt.Errorf("%d registration(s) still pending after 4 minutes", p)
		}
	}
	if err := fsck(*exe, cfg); err != nil {
		return err
	}
	sessions, _ := os.ReadDir(filepath.Join(data, "trash"))
	if len(sessions) != 0 {
		return fmt.Errorf("%d trash session(s) left after the final empty", len(sessions))
	}
	db, err := vrdb.OpenReadOnly(filepath.Join(data, "vr.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	missing := 0
	for _, rel := range rels {
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE json_extract(meta,'$.version_rel') = ?
			AND json_extract(meta,'$.source') = 'pre_delete'
			AND COALESCE(json_extract(meta,'$.retain_state'),'') <> 'recycled'
			AND COALESCE(json_extract(meta,'$.source_deleted_at'),0) > 0`, rel).Scan(&n)
		if err != nil {
			return err
		}
		if n != 1 {
			missing++
			fmt.Printf("  %s: %d live pre_delete snapshot(s), want 1\n", rel, n)
		}
	}
	fmt.Printf("summary: %d versions deleted, %d kill(s) with captures pending, trash-empty saw %d busy session(s), %d version(s) without a pre_delete snapshot, trash empty, fsck clean\n",
		len(rels), killsMid.Load(), busySeen.Load(), missing)
	if missing > 0 {
		return fmt.Errorf("%d deleted version(s) lost their pre-delete capture", missing)
	}
	if killsMid.Load() == 0 {
		return errors.New("no kill landed while captures were pending")
	}
	if busySeen.Load() == 0 {
		return errors.New("trash-empty never met a busy session")
	}
	fmt.Println("TRASHRACE PASS")
	return nil
}
