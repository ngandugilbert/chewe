package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

type llmToolSpec = llm.ToolSpec

// Info describes an installed plugin for listings.
type Info struct {
	Name    string
	Enabled bool
	Linked  bool
	Source  Source
	Plugin  *Plugin // nil when it failed to load
	Err     error
	Servers []ServerInfo
	Updated time.Time
}

// ServerInfo is one of a plugin's MCP servers.
type ServerInfo struct {
	Name, Runs, Status string
	Tools              []string
}

// List returns installed plugins sorted by name.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Info
	for name, in := range m.st.Plugins {
		out = append(out, m.infoLocked(name, in))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get describes one installed plugin.
func (m *Manager) Get(name string) (Info, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.st.Plugins[name]
	if !ok {
		return Info{}, false
	}
	return m.infoLocked(name, in), true
}

func (m *Manager) infoLocked(name string, in *installed) Info {
	inf := Info{Name: name, Enabled: in.Enabled, Linked: in.Linked, Source: in.Source, Plugin: m.loaded[name], Err: m.failed[name],
		Updated: in.UpdatedAt}
	if inf.Updated.IsZero() {
		inf.Updated = in.InstalledAt
	}
	if p := inf.Plugin; p != nil {
		var names []string
		for n := range p.Servers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			si := ServerInfo{Name: n, Runs: p.Servers[n].Describe(), Status: "off"}
			switch s := m.servers[name+"/"+n]; {
			case s != nil:
				si.Status, si.Tools = s.status, s.tools
			case in.Enabled && !m.cfg.Servers:
				si.Status = "not started: plugin MCP servers are turned off in the config"
			case in.Enabled:
				si.Status = "not started"
			}
			inf.Servers = append(inf.Servers, si)
		}
	}
	return inf
}

// Install installs a plugin from a source (see ParseSource). With link, a
// local folder is used in place instead of copied, so edits to it show up
// after /plugins reload.
func (m *Manager) Install(ctx context.Context, from string, link bool) (Info, error) {
	src, err := ParseSource(from)
	if err != nil {
		return Info{}, err
	}
	if link && src.Kind != "local" {
		return Info{}, errors.New("--link works only with a local folder")
	}
	var entry *MarketEntry
	fetchFrom := src
	if src.Kind == "marketplace" {
		mk, err := m.marketplace(src.Market)
		if err != nil {
			return Info{}, err
		}
		e, ok := mk.Find(src.Plugin)
		if !ok {
			return Info{}, fmt.Errorf("marketplace %s has no plugin %q (/plugins browse %s lists them)", src.Market, src.Plugin, src.Market)
		}
		if fetchFrom, err = mk.source(e); err != nil {
			return Info{}, err
		}
		entry = &e
	}

	var name, dir string
	if link {
		p, err := Load(src.Path, "", "")
		if err != nil {
			return Info{}, err
		}
		name, dir = p.Name, src.Path
	} else {
		stage, err := os.MkdirTemp(m.cfg.Dir, ".install-")
		if err != nil {
			return Info{}, err
		}
		defer func() { _ = removeAll(stage) }()
		dir = filepath.Join(stage, "plugin")
		if err := fetch(ctx, fetchFrom, dir); err != nil {
			return Info{}, err
		}
		fallback := ""
		if entry != nil {
			if err := writeEntryManifest(dir, *entry); err != nil {
				return Info{}, err
			}
			fallback = entry.Name
		} else if fetchFrom.Sub != "" {
			fallback = filepath.Base(fetchFrom.Sub)
		} else if fetchFrom.Kind == "git" {
			fallback = strings.TrimSuffix(filepath.Base(fetchFrom.URL), ".git")
		}
		p, err := Load(dir, fallback, "")
		if err != nil {
			return Info{}, err
		}
		name = p.Name
		if entry != nil {
			name = CleanName(entry.Name)
		}
	}

	m.mu.Lock()
	if _, dup := m.st.Plugins[name]; dup {
		m.mu.Unlock()
		return Info{}, fmt.Errorf("%s is already installed: /plugins update %s gets the latest version", name, name)
	}
	m.mu.Unlock()
	if !link {
		if err := os.MkdirAll(filepath.Dir(m.installDir(name)), 0o700); err != nil {
			return Info{}, err
		}
		_ = removeAll(m.installDir(name)) // leftovers of an interrupted uninstall
		if err := os.Rename(dir, m.installDir(name)); err != nil {
			return Info{}, err
		}
	}
	if err := os.MkdirAll(m.dataDir(name), 0o700); err != nil {
		return Info{}, err
	}
	m.mu.Lock()
	m.st.Plugins[name] = &installed{Source: src, Linked: link, Enabled: true, InstalledAt: time.Now()}
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return Info{}, err
	}
	m.loadAll()
	m.startServers(name)
	inf, _ := m.Get(name)
	return inf, nil
}

// Uninstall removes a plugin and its files (its data folder is kept, as
// plugins expect it to survive reinstalls). A linked folder is left alone.
func (m *Manager) Uninstall(name string) error {
	m.mu.Lock()
	in, ok := m.st.Plugins[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no plugin named %q is installed", name)
	}
	m.mu.Unlock()
	m.stopServers(name)
	m.mu.Lock()
	delete(m.st.Plugins, name)
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if !in.Linked {
		if err := removeAll(m.installDir(name)); err != nil {
			return err
		}
	}
	m.loadAll()
	return nil
}

// SetEnabled turns a plugin on or off: its skills, commands and MCP tools
// come and go together.
func (m *Manager) SetEnabled(name string, on bool) error {
	m.mu.Lock()
	in, ok := m.st.Plugins[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no plugin named %q is installed", name)
	}
	in.Enabled = on
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if on {
		m.startServers(name)
	} else {
		m.stopServers(name)
	}
	return nil
}

// Update fetches the latest version of a plugin from where it came from.
// Linked plugins are reloaded in place.
func (m *Manager) Update(ctx context.Context, name string) error {
	m.mu.Lock()
	in, ok := m.st.Plugins[name]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no plugin named %q is installed", name)
	}
	src, linked, enabled := in.Source, in.Linked, in.Enabled
	m.mu.Unlock()

	if !linked {
		var entry *MarketEntry
		fetchFrom := src
		if src.Kind == "marketplace" {
			if err := m.UpdateMarketplace(ctx, src.Market); err != nil {
				return err
			}
			mk, err := m.marketplace(src.Market)
			if err != nil {
				return err
			}
			e, ok := mk.Find(src.Plugin)
			if !ok {
				return fmt.Errorf("marketplace %s no longer lists %s", src.Market, src.Plugin)
			}
			if fetchFrom, err = mk.source(e); err != nil {
				return err
			}
			entry = &e
		}
		stage, err := os.MkdirTemp(m.cfg.Dir, ".update-")
		if err != nil {
			return err
		}
		defer func() { _ = removeAll(stage) }()
		fresh := filepath.Join(stage, "plugin")
		if err := fetch(ctx, fetchFrom, fresh); err != nil {
			return err
		}
		if entry != nil {
			if err := writeEntryManifest(fresh, *entry); err != nil {
				return err
			}
		}
		if _, err := Load(fresh, name, ""); err != nil {
			return fmt.Errorf("the new version doesn't load, so the old one is kept: %w", err)
		}
		m.stopServers(name)
		old := filepath.Join(stage, "old")
		if err := os.Rename(m.installDir(name), old); err != nil {
			return err
		}
		if err := os.Rename(fresh, m.installDir(name)); err != nil {
			_ = os.Rename(old, m.installDir(name))
			return err
		}
	} else {
		m.stopServers(name)
	}
	m.mu.Lock()
	in.UpdatedAt = time.Now()
	err := m.saveLocked()
	m.mu.Unlock()
	m.loadAll()
	if enabled {
		m.startServers(name)
	}
	return err
}

// Reload re-reads every plugin from disk and restarts their MCP servers.
func (m *Manager) Reload() {
	m.Close()
	m.loadAll()
	m.mu.Lock()
	var names []string
	for name, in := range m.st.Plugins {
		if in.Enabled {
			names = append(names, name)
		}
	}
	m.mu.Unlock()
	for _, n := range names {
		m.startServers(n)
	}
}

// ---- marketplaces ----

// MarketInfo describes an added marketplace.
type MarketInfo struct {
	Name        string
	Description string
	Source      Source
	Plugins     []MarketEntry
	Err         error
}

// AddMarketplace adds a plugin catalog from a folder or repository.
func (m *Manager) AddMarketplace(ctx context.Context, from string) (MarketInfo, error) {
	src, err := ParseSource(from)
	if err != nil {
		return MarketInfo{}, err
	}
	if src.Kind == "marketplace" {
		return MarketInfo{}, errors.New("give the marketplace's folder, repository or git URL")
	}
	stage, err := os.MkdirTemp(m.cfg.Dir, ".market-")
	if err != nil {
		return MarketInfo{}, err
	}
	defer func() { _ = removeAll(stage) }()
	dir := filepath.Join(stage, "m")
	if err := fetch(ctx, src, dir); err != nil {
		return MarketInfo{}, err
	}
	mk, err := readMarketplace(dir)
	if err != nil {
		return MarketInfo{}, err
	}
	name := CleanName(mk.Name)
	if name == "" {
		return MarketInfo{}, errors.New("the marketplace has no name")
	}
	m.mu.Lock()
	_, dup := m.st.Marketplaces[name]
	m.mu.Unlock()
	if dup {
		return MarketInfo{}, fmt.Errorf("marketplace %s is already added (/plugins marketplace update %s refreshes it)", name, name)
	}
	if err := os.MkdirAll(filepath.Dir(m.marketDir(name)), 0o700); err != nil {
		return MarketInfo{}, err
	}
	_ = removeAll(m.marketDir(name))
	if err := os.Rename(dir, m.marketDir(name)); err != nil {
		return MarketInfo{}, err
	}
	m.mu.Lock()
	m.st.Marketplaces[name] = &market{Source: src, AddedAt: time.Now()}
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return MarketInfo{}, err
	}
	return m.marketInfo(name), nil
}

// RemoveMarketplace forgets a catalog. Plugins installed from it stay.
func (m *Manager) RemoveMarketplace(name string) error {
	m.mu.Lock()
	if _, ok := m.st.Marketplaces[name]; !ok {
		m.mu.Unlock()
		return fmt.Errorf("no marketplace named %q", name)
	}
	delete(m.st.Marketplaces, name)
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return removeAll(m.marketDir(name))
}

// UpdateMarketplace fetches a catalog again.
func (m *Manager) UpdateMarketplace(ctx context.Context, name string) error {
	m.mu.Lock()
	mk, ok := m.st.Marketplaces[name]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("no marketplace named %q", name)
	}
	stage, err := os.MkdirTemp(m.cfg.Dir, ".market-")
	if err != nil {
		return err
	}
	defer func() { _ = removeAll(stage) }()
	dir := filepath.Join(stage, "m")
	if err := fetch(ctx, mk.Source, dir); err != nil {
		return err
	}
	if _, err := readMarketplace(dir); err != nil {
		return err
	}
	old := filepath.Join(stage, "old")
	if err := os.Rename(m.marketDir(name), old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(dir, m.marketDir(name))
}

// Marketplaces lists added catalogs.
func (m *Manager) Marketplaces() []MarketInfo {
	m.mu.Lock()
	var names []string
	for n := range m.st.Marketplaces {
		names = append(names, n)
	}
	m.mu.Unlock()
	sort.Strings(names)
	out := make([]MarketInfo, 0, len(names))
	for _, n := range names {
		out = append(out, m.marketInfo(n))
	}
	return out
}

func (m *Manager) marketInfo(name string) MarketInfo {
	m.mu.Lock()
	inf := MarketInfo{Name: name}
	if mk := m.st.Marketplaces[name]; mk != nil {
		inf.Source = mk.Source
	}
	m.mu.Unlock()
	mk, err := readMarketplace(m.marketDir(name))
	if err != nil {
		inf.Err = err
		return inf
	}
	inf.Description, inf.Plugins = mk.Description, mk.Plugins
	return inf
}

func (m *Manager) marketplace(name string) (*Marketplace, error) {
	m.mu.Lock()
	_, ok := m.st.Marketplaces[name]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no marketplace named %q: add it first with /plugins marketplace add <repo>", name)
	}
	return readMarketplace(m.marketDir(name))
}

// ResolvePlugin finds which marketplace lists a bare plugin name, so
// "/plugins install foo" works when exactly one does.
func (m *Manager) ResolvePlugin(name string) (string, error) {
	var hits []string
	for _, mk := range m.Marketplaces() {
		for _, e := range mk.Plugins {
			if strings.EqualFold(e.Name, name) {
				hits = append(hits, e.Name+"@"+mk.Name)
			}
		}
	}
	switch len(hits) {
	case 0:
		return "", fmt.Errorf("no added marketplace lists %q", name)
	case 1:
		return hits[0], nil
	}
	return "", fmt.Errorf("several marketplaces list %q: %s", name, strings.Join(hits, ", "))
}
