// Package collect gathers everything the dashboard displays, reading the
// filesystem and /proc at request time.
//
// This replaces scripts/stats.sh and the stats.json file it wrote once a
// minute. Rendering per request removes the staleness window, the atomic-write
// dance, and the cron entry that turned out to be the single most fragile part
// of the shell version.
package collect

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"anki-sync/internal/backup"
	"anki-sync/internal/config"
)

type Data struct {
	Up        bool
	Version   string
	Uptime    string
	Host      string
	Port      int
	Base      string
	TotalSize string

	Users     []string
	Details   []User
	Storage   Storage
	Backups   []Backup
	Policy    Policy
	Container Container
	System    System

	ActionsEnabled bool
	MaxUploadMB    int64
}

type User struct {
	Name     string
	Total    string
	LastSync string
	Entries  []Entry
}

type Entry struct {
	Name     string
	Detail   string
	Modified string
	Size     string
}

type Storage struct {
	Parts []Part
	Total string
}

type Part struct {
	Label   string
	Size    string
	Percent float64
}

type Backup struct {
	Name  string
	Kind  string
	Size  string
	Mtime string
}

type Policy struct {
	Cron string
	// KeepDays is an age, and MinKeep is the floor that applies regardless of
	// age. Both are shown, because "keep 14 days" alone would suggest a
	// long-idle container loses everything on its next backup.
	KeepDays int
	MinKeep  int
	S3       string
}

type Container struct {
	ID     string
	OS     string
	Kernel string
	Anki   string
	Uptime string
}

type System struct {
	Disk   *Meter
	Memory *Meter
	Load   []string
}

type Meter struct {
	Used    string
	Total   string
	Percent float64
}

type Collector struct {
	cfg   *config.Config
	cards *cardCache
}

func New(cfg *config.Config) *Collector {
	return &Collector{cfg: cfg, cards: newCardCache()}
}

func (c *Collector) Snapshot() Data {
	cfg := c.cfg
	collections, media := c.storageSplit()
	backupsBytes := dirSize(cfg.BackupDir)
	total := collections + media + backupsBytes

	uptime := duration(time.Since(cfg.StartedAt))

	return Data{
		Up:             c.syncUp(),
		Version:        cfg.Version,
		Uptime:         uptime,
		Host:           cfg.SyncHost,
		Port:           cfg.SyncPort,
		Base:           cfg.SyncBase,
		TotalSize:      human(dirSize(cfg.SyncBase)),
		Users:          syncUsers(),
		Details:        c.userDetails(),
		Storage:        storage(collections, media, backupsBytes, total),
		Backups:        c.backups(),
		Policy: Policy{
			Cron:     cfg.BackupCron,
			KeepDays: cfg.BackupKeepDays,
			MinKeep:  backup.MinKeep,
			S3:       cfg.S3Bucket,
		},
		Container:      c.container(uptime),
		System:         systemStats(cfg.SyncBase),
		ActionsEnabled: cfg.AuthEnabled(),
		MaxUploadMB:    cfg.MaxUploadMB,
	}
}

// syncUp probes the port rather than exec'ing the sync binary's own
// --healthcheck: a TCP connect answers the same question without forking a
// process on every page load and every poll.
func (c *Collector) syncUp() bool {
	host := c.cfg.SyncHost
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(c.cfg.SyncPort)), 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// syncUsers reads SYNC_USER1..N, the same variables the sync server itself
// reads, and keeps only the name half of user:pass.
func syncUsers() []string {
	var users []string
	for i := 1; ; i++ {
		v := strings.TrimSpace(os.Getenv(fmt.Sprintf("SYNC_USER%d", i)))
		if v == "" {
			break
		}
		users = append(users, strings.SplitN(v, ":", 2)[0])
	}
	return users
}

// userDetails walks SYNC_BASE. The layout is <user>/collection.anki2,
// <user>/media.db and <user>/media/ — confirmed against a real client sync.
// Note "media", not "collection.media": that name is the client-side
// convention, and the Python dashboard looked for it, which is why media read
// 0 B for the life of that version.
func (c *Collector) userDetails() []User {
	dirs, err := os.ReadDir(c.cfg.SyncBase)
	if err != nil {
		return nil
	}

	var out []User
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		userDir := filepath.Join(c.cfg.SyncBase, d.Name())
		u := User{Name: d.Name(), Total: human(dirSize(userDir))}

		var lastSync time.Time
		for _, db := range collectionsIn(userDir) {
			st, err := os.Stat(db)
			if err != nil {
				continue
			}
			if st.ModTime().After(lastSync) {
				lastSync = st.ModTime()
			}
			detail := "cards unavailable"
			if n, err := c.cards.count(db); err == nil {
				detail = fmt.Sprintf("%s cards", comma(n))
			}
			u.Entries = append(u.Entries, Entry{
				Name:     filepath.Base(db),
				Detail:   detail,
				Modified: st.ModTime().Format("2006-01-02 15:04"),
				Size:     human(st.Size()),
			})
		}

		mediaDir := filepath.Join(userDir, "media")
		if st, err := os.Stat(mediaDir); err == nil && st.IsDir() {
			n := 0
			if entries, err := os.ReadDir(mediaDir); err == nil {
				for _, e := range entries {
					if !e.IsDir() {
						n++
					}
				}
			}
			u.Entries = append(u.Entries, Entry{
				Name:     "media",
				Detail:   fmt.Sprintf("%s files", comma(n)),
				Modified: st.ModTime().Format("2006-01-02 15:04"),
				Size:     human(dirSize(mediaDir)),
			})
		}

		if !lastSync.IsZero() {
			u.LastSync = lastSync.Format("2006-01-02 15:04")
		}
		out = append(out, u)
	}
	return out
}

func collectionsIn(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(path, ".anki2") {
			out = append(out, path)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (c *Collector) storageSplit() (collections, media int64) {
	dirs, err := os.ReadDir(c.cfg.SyncBase)
	if err != nil {
		return 0, 0
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		userDir := filepath.Join(c.cfg.SyncBase, d.Name())
		for _, db := range collectionsIn(userDir) {
			if st, err := os.Stat(db); err == nil {
				collections += st.Size()
			}
		}
		media += dirSize(filepath.Join(userDir, "media"))
	}
	return collections, media
}

func storage(collections, media, backups, total int64) Storage {
	pct := func(n int64) float64 {
		if total == 0 {
			return 0
		}
		return float64(n) / float64(total) * 100
	}
	return Storage{
		Parts: []Part{
			{Label: "Collections", Size: human(collections), Percent: pct(collections)},
			{Label: "Media", Size: human(media), Percent: pct(media)},
			{Label: "Backups", Size: human(backups), Percent: pct(backups)},
		},
		Total: human(total),
	}
}

func (c *Collector) backups() []Backup {
	entries, err := os.ReadDir(c.cfg.BackupDir)
	if err != nil {
		return nil
	}
	type row struct {
		b   Backup
		mod time.Time
	}
	var rows []row
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tar.gz") {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		rows = append(rows, row{
			b: Backup{
				Name: e.Name(),
				// Read back from the filename, which is the only place it is
				// recorded. This used to be hardcoded to "scheduled", so a
				// backup taken from the button claimed to be one the schedule
				// had made.
				Kind:  backup.Origin(e.Name()),
				Size:  human(st.Size()),
				Mtime: st.ModTime().Format("2006-01-02 15:04"),
			},
			mod: st.ModTime(),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].mod.After(rows[j].mod) })

	out := make([]Backup, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.b)
	}
	return out
}

func (c *Collector) container(uptime string) Container {
	host, _ := os.Hostname()
	if len(host) > 12 {
		host = host[:12]
	}
	return Container{
		ID:     host,
		OS:     osRelease(),
		Kernel: kernel(),
		Anki:   c.cfg.Version,
		Uptime: uptime,
	}
}

func osRelease() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
		}
	}
	return "unknown"
}

func systemStats(base string) System {
	s := System{Disk: diskMeter(base)}

	if mem, err := os.ReadFile("/proc/meminfo"); err == nil {
		vals := map[string]int64{}
		for _, line := range strings.Split(string(mem), "\n") {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					vals[strings.TrimSuffix(parts[0], ":")] = n * 1024
				}
			}
		}
		total := vals["MemTotal"]
		avail, ok := vals["MemAvailable"]
		if !ok {
			avail = vals["MemFree"]
		}
		if total > 0 {
			s.Memory = meter(total-avail, total)
		}
	}

	// The host's load, not this container's — same caveat the page has always
	// carried.
	if load, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(load)); len(f) >= 3 {
			s.Load = f[:3]
		}
	}
	return s
}

func meter(used, total int64) *Meter {
	p := 0.0
	if total > 0 {
		p = float64(used) / float64(total) * 100
	}
	return &Meter{Used: human(used), Total: human(total), Percent: p}
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func human(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

func duration(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %ds", s/60, s%60)
	case s < 86400:
		return fmt.Sprintf("%dh %dm", s/3600, (s%3600)/60)
	default:
		return fmt.Sprintf("%dd %dh", s/86400, (s%86400)/3600)
	}
}

func comma(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
