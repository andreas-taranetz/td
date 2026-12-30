package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type todo struct {
	Description string    `json:"description"`
	Done        bool      `json:"done"`
	CreatedAt   time.Time `json:"created_at"`
	DoneAt      time.Time `json:"done_at,omitempty"`
}

type folderTodos struct {
	Items []todo `json:"items"`
}

// store is both the on-disk file format and the in-memory view of one scope.
// Views never carry Folders: saveStore merges them back into the file so
// other scopes are preserved.
type store struct {
	Items         []todo                 `json:"items"`
	HideDoneInTUI bool                   `json:"hide_done_in_tui,omitempty"`
	Folders       map[string]folderTodos `json:"folders,omitempty"`

	// Dir is the folder this view belongs to; empty means the global list.
	Dir string `json:"-"`
}

type scopeMode int

const (
	scopeAuto scopeMode = iota
	scopeGlobal
	scopeLocal
	// scopeCreateLocal is like scopeLocal but never inherits a parent's list.
	scopeCreateLocal
)

type addPosition int

type completionFrameMsg struct{}
type yankFrameMsg struct{}

type editMode int

type actionMode int

const (
	addBottom addPosition = iota
	addTop
)

const (
	editModeNone editMode = iota
	editModeNewAbove
	editModeNewBelow
	editModeCurrent
)

const (
	actionInteractive actionMode = iota
	actionAdd
	actionList
	actionListAll
	actionDelete
	actionHelp
	actionInstallSkill
	actionRemoveLocal
)

type runOptions struct {
	action      actionMode
	position    addPosition
	addArgs     []string
	sawPosition bool
	deleteIndex int
	plain       bool
	scope       scopeMode
}

type storeLocation struct {
	Path string
	// Dir is the current working directory, the key of the local section.
	Dir string
	// Local is true when the active list is the folder-scoped one.
	Local bool
	// HasLocal is true when the file already has a section for Dir or one of its parents.
	HasLocal bool
	// LocalDir is the folder whose section backs the local list: the nearest
	// match from Dir upwards, or Dir itself when none exists yet.
	LocalDir string
}

// title names the folder of the local list so it is clear which list is shown.
// A positive width truncates the path from its start so the end, the part
// that tells projects apart, stays visible.
func (l storeLocation) title(width int) string {
	const prefix = "Todo: "
	if !l.Local {
		return "Todo:"
	}

	path := shortenPath(l.listDir())
	// Room left after the app padding (2 per side) and the title's own padding.
	if room := width - 4 - 2 - len(prefix); width > 0 {
		runes := []rune(path)
		switch {
		case room < 2:
			path = "…"
		case len(runes) > room:
			path = "…" + string(runes[len(runes)-room+1:])
		}
	}
	return prefix + path
}

func (l storeLocation) listDir() string {
	if l.LocalDir != "" {
		return l.LocalDir
	}
	return l.Dir
}

const skillMD = `---
name: td
description: use, add, list, delete, manage todos with td CLI — non-interactive flag usage
---

` + "`" + `td` + "`" + ` is a personal todo list CLI. Agents use it **non-interactively only** via flags. Always pass ` + "`" + `-p` + "`" + ` for plain, parseable output. Never run ` + "`" + `td` + "`" + ` without an action flag or positional arg — that opens a blocking interactive TUI.

## Usage

` + "```" + `bash
# Add
td -p "buy milk"           # add at bottom (default)
td -p -t "urgent thing"   # add at top
td -p -b "low priority"   # add at bottom

# List
td -p -l                  # list open todos
td -p -la                 # list all (incl. done)

# Delete
td -p -d 1                # delete todo #1

# Scope
td -p -L -l               # use this folder's local list (created on first add)
td -p --create-local -l   # this exact folder's list, even if a parent folder has one
td -p -g -l               # force the global list
td -p --remove-local      # delete this folder's local list (no confirmation)
` + "```" + `

## Plain output format

` + "```" + `
1. buy milk
2. urgent thing
3. [done] finished task
` + "```" + `

No ANSI codes, no timestamps. Numbers are stable within a session — use ` + "`" + `-l` + "`" + ` output to find the index before ` + "`" + `-d N` + "`" + `.

## Storage

- ` + "`" + `~/Library/Application Support/td/todos.json` + "`" + ` holds the global list and all folder-local lists
- Without a scope flag, td uses the local list if the current folder or a parent folder already has one, otherwise the global list
- ` + "`" + `-L` + "`" + ` forces the local list (the nearest existing one, else a new one for the current folder, created by the first add); ` + "`" + `--create-local` + "`" + ` uses the exact current folder's list and creates it if missing, even when a parent folder has one; ` + "`" + `-g` + "`" + ` forces global

## Gotchas

- ` + "`" + `td` + "`" + ` with no action → blocking TUI. Always pair with ` + "`" + `-l` + "`" + `, ` + "`" + `-la` + "`" + `, ` + "`" + `-d N` + "`" + `, or a positional arg.
- Without ` + "`" + `-p` + "`" + `: ANSI color codes + timestamps in output → breaks grep/parsing.
- Output does not say which list was used. Pass ` + "`" + `-g` + "`" + ` or ` + "`" + `-L` + "`" + ` explicitly when the scope matters.
`

func runInstallSkill() error {
	dir, err := os.MkdirTemp("", "td-skill-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skillMD), 0644); err != nil {
		return fmt.Errorf("write SKILL.md: %w", err)
	}

	cmd := exec.Command("npx", "skills", "add", dir)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}

	if opts.action == actionHelp {
		printHelp()
		return nil
	}

	if opts.action == actionInstallSkill {
		return runInstallSkill()
	}

	if opts.action == actionRemoveLocal {
		return runRemoveLocal()
	}

	s, location, err := loadStore(opts.scope)
	if err != nil {
		return err
	}

	switch opts.action {
	case actionList:
		return printTodos(s, false, opts.plain, location)
	case actionListAll:
		return printTodos(s, true, opts.plain, location)
	case actionAdd:
		return runAdd(opts.addArgs, opts.position, opts.plain, s, location)
	case actionDelete:
		return runDelete(opts.deleteIndex, opts.plain, s, location)
	default:
		return runInteractive(s, location)
	}
}

func runRemoveLocal() error {
	dir, err := currentDir()
	if err != nil {
		return err
	}
	file, err := readStoreFile(globalDataPath())
	if err != nil {
		return err
	}
	if localDir, ok := findLocalDir(file, dir); ok {
		dir = localDir
	}
	removed, err := removeLocalStore(globalDataPath(), dir)
	if err != nil {
		return err
	}
	if !removed {
		fmt.Printf("no local list for %s\n", dir)
		return nil
	}
	fmt.Printf("removed local list for %s\n", dir)
	return nil
}

func parseArgs(args []string) (runOptions, error) {
	opts := runOptions{
		action:   actionInteractive,
		position: addBottom,
		addArgs:  make([]string, 0, len(args)),
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-l", "--list":
			if len(opts.addArgs) > 0 {
				return runOptions{}, errors.New("list flag cannot be combined with todo text")
			}
			if opts.sawPosition {
				return runOptions{}, errors.New("list flag cannot be combined with add position flags")
			}
			if opts.action != actionInteractive {
				return runOptions{}, errors.New("list flag cannot be combined with other action flags")
			}
			opts.action = actionList
		case "-la", "--list-all":
			if len(opts.addArgs) > 0 {
				return runOptions{}, errors.New("list-all flag cannot be combined with todo text")
			}
			if opts.sawPosition {
				return runOptions{}, errors.New("list-all flag cannot be combined with add position flags")
			}
			if opts.action != actionInteractive {
				return runOptions{}, errors.New("list-all flag cannot be combined with other action flags")
			}
			opts.action = actionListAll
		case "help", "-h", "--help":
			if len(args) != 1 {
				return runOptions{}, errors.New("help flag cannot be combined with other arguments")
			}
			opts.action = actionHelp
		case "-d", "--delete":
			if opts.action != actionInteractive {
				return runOptions{}, errors.New("delete flag cannot be combined with other action flags")
			}
			if len(opts.addArgs) > 0 {
				return runOptions{}, errors.New("delete flag cannot be combined with todo text")
			}
			if opts.sawPosition {
				return runOptions{}, errors.New("delete flag cannot be combined with add position flags")
			}
			if i+1 >= len(args) {
				return runOptions{}, errors.New("delete flag requires an index argument")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return runOptions{}, fmt.Errorf("delete index must be a positive integer, got %q", args[i])
			}
			opts.action = actionDelete
			opts.deleteIndex = n
		case "-t", "--top":
			if opts.action == actionList || opts.action == actionListAll {
				return runOptions{}, errors.New("add position flags cannot be combined with list flags")
			}
			if opts.action == actionDelete {
				return runOptions{}, errors.New("add position flags cannot be combined with delete flag")
			}
			opts.position = addTop
			opts.sawPosition = true
		case "-b", "--bottom":
			if opts.action == actionList || opts.action == actionListAll {
				return runOptions{}, errors.New("add position flags cannot be combined with list flags")
			}
			if opts.action == actionDelete {
				return runOptions{}, errors.New("add position flags cannot be combined with delete flag")
			}
			opts.position = addBottom
			opts.sawPosition = true
		case "--install-skill":
			if len(args) != 1 {
				return runOptions{}, errors.New("--install-skill cannot be combined with other arguments")
			}
			opts.action = actionInstallSkill
		case "-p", "--plain":
			opts.plain = true
		case "--remove-local":
			if opts.action != actionInteractive || len(opts.addArgs) > 0 || opts.sawPosition {
				return runOptions{}, errors.New("remove-local flag cannot be combined with other action flags or todo text")
			}
			opts.action = actionRemoveLocal
		case "-g", "--global", "-L", "--local", "--create-local":
			scope := map[string]scopeMode{
				"-g": scopeGlobal, "--global": scopeGlobal,
				"-L": scopeLocal, "--local": scopeLocal,
				"--create-local": scopeCreateLocal,
			}[arg]
			if opts.scope != scopeAuto && opts.scope != scope {
				return runOptions{}, errors.New("global, local and create-local flags cannot be combined")
			}
			opts.scope = scope
		default:
			if strings.HasPrefix(arg, "-") {
				return runOptions{}, fmt.Errorf("unknown flag: %s", arg)
			}
			if opts.action == actionList {
				return runOptions{}, errors.New("list flag cannot be combined with todo text")
			}
			if opts.action == actionListAll {
				return runOptions{}, errors.New("list-all flag cannot be combined with todo text")
			}
			if opts.action == actionDelete {
				return runOptions{}, errors.New("delete flag cannot be combined with todo text")
			}
			opts.addArgs = append(opts.addArgs, args[i:]...)
			i = len(args)
		}
	}

	if len(opts.addArgs) > 0 || opts.sawPosition {
		opts.action = actionAdd
	}

	if opts.action == actionRemoveLocal && opts.scope != scopeAuto {
		return runOptions{}, errors.New("remove-local flag cannot be combined with global or local flags")
	}

	return opts, nil
}

func runAdd(args []string, position addPosition, plain bool, s store, location storeLocation) error {
	description := strings.TrimSpace(strings.Join(args, " "))
	if description == "" {
		return errors.New("todo description cannot be empty")
	}

	item := todo{
		Description: description,
		CreatedAt:   time.Now(),
	}
	if position == addTop {
		s.Items = append([]todo{item}, s.Items...)
	} else {
		s.Items = append(s.Items, item)
	}

	if err := saveStore(location.Path, s); err != nil {
		return err
	}

	return printTodos(s, false, plain, location)
}

func runDelete(index int, plain bool, s store, location storeLocation) error {
	open := make([]int, 0, len(s.Items))
	for i, item := range s.Items {
		if !item.Done {
			open = append(open, i)
		}
	}

	if index < 1 || index > len(open) {
		return fmt.Errorf("no item %d (have %d open)", index, len(open))
	}

	itemIndex := open[index-1]
	s.Items = append(s.Items[:itemIndex], s.Items[itemIndex+1:]...)

	if err := saveStore(location.Path, s); err != nil {
		return err
	}

	return printTodos(s, false, plain, location)
}

func printTodos(s store, showAll bool, plain bool, location storeLocation) error {
	visible := make([]todo, 0, len(s.Items))
	for _, item := range s.Items {
		if !showAll && item.Done {
			continue
		}
		visible = append(visible, item)
	}

	count := len(visible)
	indexWidth := len(fmt.Sprintf("%d", count))
	if indexWidth < 1 {
		indexWidth = 1
	}

	if plain {
		n := 1
		for _, item := range visible {
			if showAll && item.Done {
				fmt.Printf("%d. [done] %s\n", n, item.Description)
			} else {
				fmt.Printf("%d. %s\n", n, item.Description)
			}
			n++
		}
		return nil
	}

	var b strings.Builder
	b.WriteString(titleStyle.Render(location.title(0)))
	b.WriteString("\n")
	b.WriteString("\n")
	now := time.Now()
	listWidth := 0
	for i, item := range visible {
		index := accentStyle.Render(fmt.Sprintf("%*d.", indexWidth, i+1))
		prefix := fmt.Sprintf("%s %s", index, item.Description)
		if showAll {
			checkbox := openBoxStyle.Render("[ ]")
			text := item.Description
			if item.Done {
				checkbox = doneBoxStyle.Render("[✓]")
				text = doneTextStyle.Render(text)
			}
			prefix = fmt.Sprintf("%s %s %s", index, checkbox, text)
		}
		line := renderAlignedRow(prefix, taskTimestampText(item, now), listWidth, false)
		b.WriteString(line)
		b.WriteString("\n")
	}

	if count == 0 {
		if showAll {
			b.WriteString(mutedStyle.Render("no todos"))
		} else {
			b.WriteString(mutedStyle.Render("no open todos"))
		}
	} else {
		b.WriteString("\n")
		if showAll {
			done := 0
			for _, item := range s.Items {
				if item.Done {
					done++
				}
			}
			b.WriteString(subtitleStyle.Render(fmt.Sprintf("%d items, %d done", count, done)))
		}
	}

	lipgloss.Fprintln(os.Stdout, appStyle(0).Render(strings.TrimRight(b.String(), "\n")))
	return nil
}

func runInteractive(s store, location storeLocation) error {
	m := newModel(s, location)
	p := tea.NewProgram(m)
	finalModel, err := p.Run()
	if err != nil {
		return err
	}

	result, ok := finalModel.(model)
	if !ok {
		return nil
	}

	if result.err != nil {
		return result.err
	}

	return nil
}

func printHelp() {
	cmd := commandName()
	fmt.Printf("%s - simple terminal todo app\n", cmd)
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Printf("  %s                 open interactive mode\n", cmd)
	fmt.Printf("  %s --help          show help\n", cmd)
	fmt.Printf("  %s \"buy milk\"      add a todo at the bottom\n", cmd)
	fmt.Printf("  %s -t \"buy milk\"   add a todo at the top\n", cmd)
	fmt.Printf("  %s -l              list open todos\n", cmd)
	fmt.Printf("  %s -la             list all todos\n", cmd)
	fmt.Printf("  %s -d 2            delete open todo #2\n", cmd)
	fmt.Printf("  %s -L [...]        use this folder's local list (created on first add)\n", cmd)
	fmt.Printf("  %s --create-local [...] use this exact folder's local list, creating it even if a parent has one\n", cmd)
	fmt.Printf("  %s -g [...]        use the global list\n", cmd)
	fmt.Printf("  %s --remove-local  delete this folder's local list\n", cmd)
	fmt.Printf("  %s -p -l           plain output (no colors/timestamps)\n", cmd)
	fmt.Printf("  %s --install-skill install Claude Code skill via npx skills\n", cmd)
	fmt.Println()
	fmt.Println("Interactive controls:")
	fmt.Println("  j/down   move down")
	fmt.Println("  k/up     move up")
	fmt.Println("  gg       jump top")
	fmt.Println("  G        jump bottom")
	fmt.Println("  i        edit from start")
	fmt.Println("  a        edit from end")
	fmt.Println("  o        new below")
	fmt.Println("  O        new above")
	fmt.Println("  J/S-down move item down")
	fmt.Println("  K/S-up   move item up")
	fmt.Println("  x/enter  toggle done")
	fmt.Println("  d        delete item")
	fmt.Println("  D        delete all done")
	fmt.Println("  u        undo last change")
	fmt.Println("  ctrl+r   redo")
	fmt.Println("  y        yank/copy item to clipboard")
	fmt.Println("  p        paste clipboard as new item below")
	fmt.Println("  l        open link(s) in item")
	fmt.Println("  h        show/hide done")
	fmt.Println("  w        wrap text")
	fmt.Println("  ctrl+l   switch to this folder's local list")
	fmt.Println("  ctrl+g   switch to the global list")
	fmt.Println("  ctrl+a   overview of open todos in all lists (same item keys as the list; }/{ jump between lists)")
	fmt.Println("  ctrl+x   remove this folder's local list (asks to confirm)")
	fmt.Println("  q        quit")
	fmt.Println()
	fmt.Printf("Data file: %s\n", globalDataPath())
	fmt.Println("Without -g/-L, the local list is used if this folder or a parent already has one.")
}

func commandName() string {
	name := filepath.Base(os.Args[0])
	if name == "" || name == "." {
		return "td"
	}
	return name
}

func globalDataPath() string {
	base, err := os.UserConfigDir()
	if err != nil {
		return ".td.json"
	}
	return filepath.Join(base, "td", "todos.json")
}

func currentDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve current directory: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir, nil
}

func readStoreFile(path string) (store, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store{}, nil
		}
		return store{}, fmt.Errorf("read todos: %w", err)
	}

	var s store
	if err := json.Unmarshal(data, &s); err != nil {
		return store{}, fmt.Errorf("parse todos: %w", err)
	}
	return s, nil
}

func loadStore(mode scopeMode) (store, storeLocation, error) {
	dir, err := currentDir()
	if err != nil {
		return store{}, storeLocation{}, err
	}
	return loadStoreAt(globalDataPath(), dir, mode)
}

// homeDir is symlink-resolved like currentDir, so the two stay comparable.
func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	return home
}

// findLocalDir returns the nearest folder from dir upwards that has a local
// section. The home directory only matches when it is dir itself, otherwise a
// list there would capture every folder below it.
func findLocalDir(file store, dir string) (string, bool) {
	if _, ok := file.Folders[dir]; ok {
		return dir, true
	}

	home := homeDir()
	for parent := filepath.Dir(dir); parent != dir; parent = filepath.Dir(parent) {
		dir = parent
		if dir == home {
			break
		}
		if _, ok := file.Folders[dir]; ok {
			return dir, true
		}
	}
	return "", false
}

func loadStoreAt(path, dir string, mode scopeMode) (store, storeLocation, error) {
	file, err := readStoreFile(path)
	if err != nil {
		return store{}, storeLocation{}, err
	}

	localDir, hasLocal := findLocalDir(file, dir)
	if mode == scopeCreateLocal {
		_, hasLocal = file.Folders[dir]
		localDir = dir
	}
	if !hasLocal {
		localDir = dir
	}
	local := mode == scopeLocal || mode == scopeCreateLocal || (mode == scopeAuto && hasLocal)
	location := storeLocation{Path: path, Dir: dir, Local: local, HasLocal: hasLocal, LocalDir: localDir}

	if local {
		return store{Items: file.Folders[localDir].Items, HideDoneInTUI: file.HideDoneInTUI, Dir: localDir}, location, nil
	}
	file.Folders = nil
	return file, location, nil
}

// saveStore writes one scope's view back into the shared file, leaving the
// other scopes as they are on disk.
func saveStore(path string, s store) error {
	file, err := readStoreFile(path)
	if err != nil {
		return err
	}

	file.HideDoneInTUI = s.HideDoneInTUI
	if s.Dir != "" {
		if file.Folders == nil {
			file.Folders = map[string]folderTodos{}
		}
		items := s.Items
		if items == nil {
			items = []todo{}
		}
		file.Folders[s.Dir] = folderTodos{Items: items}
	} else {
		file.Items = s.Items
	}

	return writeStoreFile(path, file)
}

// removeLocalStore drops the folder's section and reports whether one existed.
func removeLocalStore(path, dir string) (bool, error) {
	file, err := readStoreFile(path)
	if err != nil {
		return false, err
	}
	if _, ok := file.Folders[dir]; !ok {
		return false, nil
	}

	delete(file.Folders, dir)
	return true, writeStoreFile(path, file)
}

func writeStoreFile(path string, file store) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode todos: %w", err)
	}

	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write todos: %w", err)
	}

	return nil
}

type keyMap struct {
	Up          key.Binding
	Down        key.Binding
	Top         key.Binding
	Bottom      key.Binding
	MoveUp      key.Binding
	MoveDown    key.Binding
	EditStart   key.Binding
	EditEnd     key.Binding
	OpenBelow   key.Binding
	OpenAbove   key.Binding
	Toggle      key.Binding
	Delete      key.Binding
	ClearDone   key.Binding
	ToggleAll   key.Binding
	Quit        key.Binding
	Cancel      key.Binding
	Help        key.Binding
	WrapText    key.Binding
	Yank        key.Binding
	Paste       key.Binding
	OpenLinks   key.Binding
	Local       key.Binding
	Global      key.Binding
	RemoveLocal key.Binding
	Overview    key.Binding
	Undo        key.Binding
	Redo        key.Binding
	width       int
}

func (k keyMap) ShortHelp() []key.Binding {
	return []key.Binding{k.Toggle, k.Help, k.Quit}
}

func (k keyMap) FullHelp() [][]key.Binding {
	switch {
	case k.width > 0 && k.width < 58:
		return [][]key.Binding{
			{k.Up, k.Down, k.Top, k.Bottom, k.EditStart, k.EditEnd, k.OpenBelow, k.OpenAbove, k.Toggle, k.Delete, k.ClearDone, k.MoveUp, k.MoveDown, k.ToggleAll, k.WrapText, k.Yank, k.Paste, k.OpenLinks, k.Local, k.Global, k.Overview, k.RemoveLocal, k.Undo, k.Redo, k.Help, k.Cancel, k.Quit},
		}
	case k.width < 82:
		return [][]key.Binding{
			{k.Up, k.Down, k.Top, k.Bottom, k.EditStart, k.EditEnd, k.OpenBelow, k.OpenAbove, k.Cancel, k.Toggle, k.Delete, k.ClearDone},
			{k.MoveUp, k.MoveDown, k.ToggleAll, k.WrapText, k.Yank, k.Paste, k.OpenLinks, k.Local, k.Global, k.Overview, k.RemoveLocal, k.Undo, k.Redo, k.Help, k.Quit},
		}
	case k.width < 105:
		return [][]key.Binding{
			{k.Up, k.Down, k.Top, k.Bottom, k.EditStart, k.EditEnd, k.OpenBelow, k.OpenAbove},
			{k.Toggle, k.Delete, k.ClearDone, k.MoveUp, k.MoveDown, k.Yank, k.Paste, k.OpenLinks, k.Undo, k.Redo},
			{k.ToggleAll, k.WrapText, k.Local, k.Global, k.Overview, k.RemoveLocal, k.Help, k.Cancel, k.Quit},
		}
	case k.width < 130:
		return [][]key.Binding{
			{k.Up, k.Down, k.Top, k.Bottom, k.Help, k.Cancel, k.Quit},
			{k.EditStart, k.EditEnd, k.OpenBelow, k.OpenAbove, k.Yank, k.Paste},
			{k.Toggle, k.Delete, k.ClearDone, k.MoveUp, k.MoveDown, k.OpenLinks, k.Undo, k.Redo},
			{k.ToggleAll, k.WrapText, k.Local, k.Global, k.Overview, k.RemoveLocal},
		}
	default:
		return [][]key.Binding{
			{k.Up, k.Down, k.Top, k.Bottom, k.Help},
			{k.EditStart, k.EditEnd, k.OpenBelow, k.OpenAbove, k.Cancel},
			{k.Toggle, k.Delete, k.ClearDone, k.MoveUp, k.MoveDown, k.Undo, k.Redo},
			{k.ToggleAll, k.WrapText, k.Yank, k.Paste, k.OpenLinks},
			{k.Local, k.Global, k.Overview, k.RemoveLocal, k.Quit},
		}
	}
}

var keys = keyMap{
	Up: key.NewBinding(
		key.WithKeys("k", "up"),
		key.WithHelp("k/up", "move up"),
	),
	Down: key.NewBinding(
		key.WithKeys("j", "down"),
		key.WithHelp("j/down", "move down"),
	),
	Top: key.NewBinding(
		key.WithKeys("g"),
		key.WithHelp("gg", "jump top"),
	),
	Bottom: key.NewBinding(
		key.WithKeys("G"),
		key.WithHelp("G", "jump bottom"),
	),
	MoveUp: key.NewBinding(
		key.WithKeys("K", "shift+up"),
		key.WithHelp("K/S-up", "move item up"),
	),
	MoveDown: key.NewBinding(
		key.WithKeys("J", "shift+down"),
		key.WithHelp("J/S-down", "move item down"),
	),
	EditStart: key.NewBinding(
		key.WithKeys("i", "I"),
		key.WithHelp("i", "edit from start"),
	),
	EditEnd: key.NewBinding(
		key.WithKeys("a", "A"),
		key.WithHelp("a", "edit from end"),
	),
	OpenBelow: key.NewBinding(
		key.WithKeys("o"),
		key.WithHelp("o", "new below"),
	),
	OpenAbove: key.NewBinding(
		key.WithKeys("O"),
		key.WithHelp("O", "new above"),
	),
	Toggle: key.NewBinding(
		key.WithKeys("x", "enter", "space"),
		key.WithHelp("x/enter", "toggle done"),
	),
	Delete: key.NewBinding(
		key.WithKeys("d"),
		key.WithHelp("d", "delete item"),
	),
	ClearDone: key.NewBinding(
		key.WithKeys("D"),
		key.WithHelp("D", "delete all done"),
	),
	ToggleAll: key.NewBinding(
		key.WithKeys("h"),
		key.WithHelp("h", "show/hide done"),
	),
	Quit: key.NewBinding(
		key.WithKeys("q", "ctrl+c"),
		key.WithHelp("q", "quit"),
	),
	Cancel: key.NewBinding(
		key.WithKeys("esc"),
		key.WithHelp("esc", "cancel add"),
	),
	Help: key.NewBinding(
		key.WithKeys("?"),
		key.WithHelp("?", "toggle help"),
	),
	WrapText: key.NewBinding(
		key.WithKeys("w"),
		key.WithHelp("w", "wrap text"),
	),
	Yank: key.NewBinding(
		key.WithKeys("y"),
		key.WithHelp("y", "yank/copy"),
	),
	Paste: key.NewBinding(
		key.WithKeys("p"),
		key.WithHelp("p", "paste below"),
	),
	OpenLinks: key.NewBinding(
		key.WithKeys("l"),
		key.WithHelp("l", "open link(s)"),
	),
	Local: key.NewBinding(
		key.WithKeys("ctrl+l"),
		key.WithHelp("ctrl+l", "show local"),
	),
	Overview: overviewKey,
	Undo:     undoKey,
	Redo:     redoKey,
	RemoveLocal: key.NewBinding(
		key.WithKeys("ctrl+x"),
		key.WithHelp("ctrl+x", "remove local list"),
	),
	Global: key.NewBinding(
		key.WithKeys("ctrl+g"),
		key.WithHelp("ctrl+g", "show global"),
	),
}

type model struct {
	store               store
	location            storeLocation
	cursor              int
	showAll             bool
	directionalNewItem  int
	help                help.Model
	showHelp            bool
	editMode            editMode
	input               string
	inputCursor         int
	insertAt            int
	editIndex           int
	pendingG            bool
	confirmRemoveLocal  bool
	overview            bool
	ovRows              []ovRow
	ovCursor            int
	ovAnimRow           ovRow
	ovEditDir           string
	ovEditRow           int
	pendingBracket      string
	ovOpen              int
	ovDone              int
	animatingDoneIndex  int
	animatingDoneFrames int
	yankAnimatingIndex  int
	yankAnimatingFrames int
	err                 error
	width               int
	height              int
	wrapText            bool
	history             history
	notice              string
}

func newModel(s store, location storeLocation) model {
	h := help.New()
	h.ShowAll = false
	h.Styles.FullKey = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	h.Styles.FullDesc = lipgloss.NewStyle().Foreground(lipgloss.Color("250"))

	return model{
		store:              s,
		location:           location,
		showAll:            !s.HideDoneInTUI,
		help:               h,
		insertAt:           -1,
		editIndex:          -1,
		animatingDoneIndex: -1,
		yankAnimatingIndex: -1,
	}
}

func (m model) Init() tea.Cmd {
	return nil
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.help.SetWidth(msg.Width - 4)
		keys.width = msg.Width - 4
	case completionFrameMsg:
		if m.animatingDoneFrames > 0 {
			m.animatingDoneFrames--
			if m.animatingDoneFrames > 0 {
				return m, nextCompletionFrame()
			}
			m.animatingDoneIndex = -1
			if m.overview {
				if err := m.refreshOverview(); err != nil {
					m.notice = err.Error()
				}
				return m, nil
			}
			m.clampCursor()
		}
	case yankFrameMsg:
		if m.yankAnimatingFrames > 0 {
			m.yankAnimatingFrames--
			if m.yankAnimatingFrames > 0 {
				return m, nextYankFrame()
			}
			m.yankAnimatingIndex = -1
		}
	case tea.PasteMsg:
		if m.isEditing() {
			m.notice = ""
			m.insertInput(msg.Content)
		}
	case tea.KeyPressMsg:
		m.notice = ""
		if m.overview && !m.isEditing() {
			return m.updateOverview(msg)
		}
		if m.isEditing() {
			if m.isDirectionalNewItemEdit() {
				switch msg.String() {
				case "up":
					return m.handleDirectionalEditKey(-1)
				case "down":
					return m.handleDirectionalEditKey(1)
				}
			}

			switch msg.String() {
			case "esc":
				m.cancelEdit()
				return m, nil
			case "enter":
				if err := m.commitInput(); err != nil {
					m.err = err
					return m, tea.Quit
				}
				return m, nil
			case "space":
				m.insertInput(" ")
				return m, nil
			case "left", "alt+left":
				if m.inputCursor > 0 {
					m.inputCursor--
				}
				return m, nil
			case "right", "alt+right":
				if m.inputCursor < len([]rune(m.input)) {
					m.inputCursor++
				}
				return m, nil
			case "backspace", "alt+backspace", "ctrl+h":
				m.backspaceInput()
				return m, nil
			default:
				if msg.Text != "" {
					m.insertInput(msg.Text)
				}
				return m, nil
			}
		}

		if m.confirmRemoveLocal {
			m.confirmRemoveLocal = false
			if msg.String() == "y" {
				if err := m.removeLocal(); err != nil {
					m.err = err
					return m, tea.Quit
				}
			}
			return m, nil
		}

		switch {
		case key.Matches(msg, keys.Quit):
			return m, tea.Quit
		case key.Matches(msg, keys.Help):
			m.pendingG = false
			m.showHelp = !m.showHelp
			m.help.ShowAll = m.showHelp
		case msg.String() == "enter" && len(m.store.Items) == 0:
			m.pendingG = false
			m.startNewItem(true)
		case key.Matches(msg, keys.Top):
			if m.pendingG {
				m.cursor = 0
				m.pendingG = false
				break
			}
			m.pendingG = true
		case key.Matches(msg, keys.Bottom):
			m.pendingG = false
			visible := m.visibleIndexes()
			if len(visible) > 0 {
				m.cursor = len(visible) - 1
			}
		case key.Matches(msg, keys.EditStart):
			m.pendingG = false
			m.startEditCurrent(false)
		case key.Matches(msg, keys.EditEnd):
			m.pendingG = false
			m.startEditCurrent(true)
		case key.Matches(msg, keys.OpenBelow):
			m.pendingG = false
			m.startNewItem(true)
		case key.Matches(msg, keys.OpenAbove):
			m.pendingG = false
			m.startNewItem(false)
		case key.Matches(msg, keys.Up):
			m.pendingG = false
			if m.cursor > 0 {
				m.cursor--
			} else if len(m.visibleIndexes()) > 0 {
				m.startDirectionalNewItem(false, -1)
			}
		case key.Matches(msg, keys.Down):
			m.pendingG = false
			if m.cursor < len(m.visibleIndexes())-1 {
				m.cursor++
			} else if len(m.visibleIndexes()) > 0 {
				m.startDirectionalNewItem(true, 1)
			}
		case key.Matches(msg, keys.WrapText):
			m.pendingG = false
			m.wrapText = !m.wrapText
		case key.Matches(msg, keys.ToggleAll):
			m.pendingG = false
			selectedIdx := -1
			visible := m.visibleIndexes()
			if m.cursor >= 0 && m.cursor < len(visible) {
				selectedIdx = visible[m.cursor]
			}
			m.showAll = !m.showAll
			m.store.HideDoneInTUI = !m.showAll
			if err := saveStore(m.location.Path, m.store); err != nil {
				m.err = err
				return m, tea.Quit
			}
			if selectedIdx >= 0 && (m.showAll || !m.store.Items[selectedIdx].Done) {
				m.cursor = m.cursorForIndex(selectedIdx)
			} else {
				m.clampCursor()
			}
		case key.Matches(msg, keys.Toggle):
			m.pendingG = false
			cmd, err := m.toggleCurrent()
			if err != nil {
				m.err = err
				return m, tea.Quit
			}
			return m, cmd
		case key.Matches(msg, keys.Delete):
			m.pendingG = false
			if err := m.deleteCurrent(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.ClearDone):
			m.pendingG = false
			if err := m.clearArchived(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.MoveUp):
			m.pendingG = false
			if err := m.moveCurrent(-1); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.MoveDown):
			m.pendingG = false
			if err := m.moveCurrent(1); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.Yank):
			m.pendingG = false
			return m, m.yankCurrent()
		case key.Matches(msg, keys.Paste):
			m.pendingG = false
			if err := m.pasteFromClipboard(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.OpenLinks):
			m.pendingG = false
			return m, m.openLinksInCurrent()
		case key.Matches(msg, keys.Local):
			m.pendingG = false
			if err := m.switchScope(scopeLocal); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.Undo):
			m.pendingG = false
			if err := m.undo(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.Redo):
			m.pendingG = false
			if err := m.redo(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.Overview):
			m.pendingG = false
			if err := m.enterOverview(); err != nil {
				m.err = err
				return m, tea.Quit
			}
		case key.Matches(msg, keys.RemoveLocal):
			m.pendingG = false
			m.confirmRemoveLocal = m.location.Local
		case key.Matches(msg, keys.Global):
			m.pendingG = false
			if err := m.switchScope(scopeGlobal); err != nil {
				m.err = err
				return m, tea.Quit
			}
		default:
			m.pendingG = false
		}
	}

	return m, nil
}

func (m model) View() tea.View {
	view := tea.NewView(m.renderView())
	view.AltScreen = true
	return view
}

func (m model) renderView() string {
	if m.overview {
		return m.overviewView()
	}
	var b strings.Builder
	b.WriteString(titleStyle.Render(m.location.title(m.width)))
	b.WriteString("\n")
	b.WriteString(subtitleStyle.Render(m.statusLine()))
	b.WriteString(m.noticeLine())
	b.WriteString("\n\n")

	if len(m.store.Items) == 0 {
		if m.isEditing() {
			b.WriteString(renderInputRow(m.input, m.inputCursor, openBoxStyle.Background(background).Render("[ ]"), m.contentWidth()))
			b.WriteString("\n")
			b.WriteString(mutedStyle.Render(m.editModeHelp()))
		} else {
			b.WriteString(mutedStyle.Render("No todos yet. Press enter to add one."))
		}
		b.WriteString("\n\n")
		b.WriteString(m.help.View(keys))
		return appStyle(m.width).Render(b.String())
	}

	visible := m.visibleIndexes()
	if len(visible) == 0 {
		if m.isEditing() {
			b.WriteString(renderInputRow(m.input, m.inputCursor, openBoxStyle.Background(background).Render("[ ]"), m.contentWidth()))
			b.WriteString("\n")
			b.WriteString(mutedStyle.Render(m.editModeHelp()))
			b.WriteString("\n\n")
		}
		b.WriteString(mutedStyle.Render("No open items. Press h to show done items."))
		b.WriteString("\n\n")
		b.WriteString(m.help.View(keys))
		return appStyle(m.width).Render(b.String())
	}

	insertRow := -1
	if m.isEditingNewItem() {
		insertRow = m.insertRow(visible)
	}

	now := time.Now()
	contentWidth := m.contentWidth()
	for row := 0; row < len(visible); row++ {
		if row == insertRow {
			b.WriteString(renderInputRow(m.input, m.inputCursor, openBoxStyle.Background(background).Render("[ ]"), contentWidth))
			b.WriteString("\n")
		}

		idx := visible[row]
		if m.isEditingCurrentIndex(idx) {
			checkbox := openBoxStyle.Background(background).Render("[ ]")
			if m.store.Items[idx].Done {
				checkbox = doneBoxStyle.Background(background).Render("[✓]")
			}
			b.WriteString(renderInputRow(m.input, m.inputCursor, checkbox, contentWidth))
			b.WriteString("\n")
			continue
		}

		item := m.store.Items[idx]
		timestamp := m.rowTimestamp(item, now)
		isSelected := row == m.cursor && !m.isEditingNewItem()
		cursor := "  "
		if isSelected {
			cursor = accentStyle.Render("->")
		}

		if m.wrapText {
			checkbox, textLines := m.rowWrappedAppearance(idx, item.Description, item.Done, isSelected, contentWidth, timestamp)
			prefix := fmt.Sprintf("%s %s ", cursor, checkbox)
			indent := strings.Repeat(" ", lipgloss.Width(prefix))
			b.WriteString(prefix + textLines[0] + "\n")
			for _, tl := range textLines[1:] {
				b.WriteString(indent + tl + "\n")
			}
			if timestamp != "" {
				b.WriteString(indent + renderTimestampText(timestamp, isSelected) + "\n")
			}
		} else {
			checkbox, text := m.rowAppearance(idx, item.Description, item.Done, isSelected, contentWidth, timestamp)
			left := fmt.Sprintf("%s %s %s", cursor, checkbox, text)
			b.WriteString(renderAlignedRow(left, timestamp, contentWidth, isSelected))
			b.WriteString("\n")
		}
	}

	if m.isEditingNewItem() && insertRow == len(visible) {
		b.WriteString(renderInputRow(m.input, m.inputCursor, openBoxStyle.Background(background).Render("[ ]"), contentWidth))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	if m.isEditing() {
		b.WriteString(mutedStyle.Render(m.editModeHelp()))
		b.WriteString("\n\n")
	}
	b.WriteString(m.help.View(keys))

	return appStyle(m.width).Render(b.String())
}

// rowTimestamp shortens the timestamp of open items as the terminal narrows.
func (m model) rowTimestamp(item todo, now time.Time) string {
	timestamp := taskTimestampText(item, now)
	if !item.Done {
		if m.width < 60 {
			return ""
		} else if m.width < 80 {
			return formatRelativeTaskTime(item.CreatedAt, now)
		}
	}
	return timestamp
}

func (m model) visibleIndexes() []int {
	indexes := make([]int, 0, len(m.store.Items))
	for i, item := range m.store.Items {
		if !m.showAll && item.Done && !(i == m.animatingDoneIndex && m.animatingDoneFrames > 0) {
			continue
		}
		indexes = append(indexes, i)
	}
	return indexes
}

func (m *model) clampCursor() {
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		m.cursor = 0
		return
	}
	if m.cursor >= len(visible) {
		m.cursor = len(visible) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}

func (m *model) toggleCurrent() (tea.Cmd, error) {
	if err := m.reload(); err != nil {
		return nil, err
	}
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		return nil, nil
	}

	idx := visible[m.cursor]
	wasDone := m.store.Items[idx].Done
	verb := "complete"
	if wasDone {
		verb = "reopen"
	}
	m.recordUndo(verb + " " + quoted(m.store.Items[idx].Description))
	m.store.Items[idx].Done = !m.store.Items[idx].Done
	if m.store.Items[idx].Done {
		m.store.Items[idx].DoneAt = time.Now()
	} else {
		m.store.Items[idx].DoneAt = time.Time{}
	}

	if err := saveStore(m.location.Path, m.store); err != nil {
		return nil, err
	}

	if !wasDone && m.store.Items[idx].Done {
		m.animatingDoneIndex = idx
		m.animatingDoneFrames = doneAnimFrames
		return nextCompletionFrame(), nil
	}

	m.animatingDoneIndex = -1

	m.clampCursor()
	return nil, nil
}

func (m model) animatedDoneAppearance(description string) (string, string) {
	runes := []rune(description)
	textLen := len(runes)

	// frames counts down from doneAnimFrames to 1; step counts up from 1 to doneAnimFrames
	step := doneAnimFrames + 1 - m.animatingDoneFrames

	// Checkbox: 3 states spread evenly across all frames
	var checkbox string
	switch {
	case m.animatingDoneFrames > doneAnimFrames*2/3:
		checkbox = accentStyle.Render("[•]")
	case m.animatingDoneFrames > doneAnimFrames/3:
		checkbox = accentStyle.Render("[✔]")
	default:
		checkbox = lipgloss.NewStyle().Foreground(lipgloss.Color("79")).Render("[✓]")
	}

	// Text: strikethrough sweeps left to right across all frames
	charsToStrike := step * textLen / doneAnimFrames
	if charsToStrike > textLen {
		charsToStrike = textLen
	}

	struck := lipgloss.NewStyle().Foreground(doneColor).Strikethrough(true).Render(string(runes[:charsToStrike]))
	var text string
	if charsToStrike < textLen {
		normal := lipgloss.NewStyle().Foreground(foreground).Render(string(runes[charsToStrike:]))
		text = struck + normal
	} else {
		text = struck
	}

	return checkbox, text
}

func (m model) rowAppearance(idx int, description string, done bool, selected bool, rowWidth int, timestamp string) (string, string) {
	if idx == m.animatingDoneIndex && m.animatingDoneFrames > 0 {
		checkbox, text := m.animatedDoneAppearance(description)
		return checkbox, truncateStyledText(text, availableDescriptionWidth(rowWidth, selected, timestamp))
	}
	if idx == m.yankAnimatingIndex && m.yankAnimatingFrames > 0 {
		checkbox, text := m.animatedYankAppearance(description)
		return checkbox, truncateStyledText(text, availableDescriptionWidth(rowWidth, selected, timestamp))
	}

	textStyle := lipgloss.NewStyle()
	if selected {
		textStyle = textStyle.Background(background)
	}

	checkbox := openBoxStyle.Render("[ ]")
	text := textStyle.Foreground(foreground).Render(description)
	if done {
		boxStyle := doneBoxStyle
		if selected {
			boxStyle = boxStyle.Background(background)
		}
		checkbox = boxStyle.Render("[✓]")
		text = textStyle.Foreground(doneColor).Strikethrough(true).Render(description)
	} else if selected {
		checkbox = openBoxStyle.Background(background).Render("[ ]")
	}

	return checkbox, truncateStyledText(text, availableDescriptionWidth(rowWidth, selected, timestamp))
}

func renderAlignedRow(left, timestamp string, width int, selected bool) string {
	if timestamp == "" {
		return left
	}
	right := renderTimestampText(timestamp, selected)
	if width <= 0 {
		return left + rightAlignSpacer(left, right, 0) + right
	}
	return left + rightAlignSpacer(left, right, width) + right
}

func availableDescriptionWidth(rowWidth int, selected bool, timestamp string) int {
	if rowWidth <= 0 {
		return 0
	}
	reserved := lipgloss.Width("   [ ] ")
	if selected {
		reserved += lipgloss.Width("->")
	} else {
		reserved += lipgloss.Width("  ")
	}
	if timestamp != "" {
		reserved += lipgloss.Width(renderTimestampText(timestamp, selected)) + 2
	}
	available := rowWidth - reserved
	if available < 4 {
		return 4
	}
	return available
}

func truncateStyledText(text string, width int) string {
	if width <= 0 || lipgloss.Width(text) <= width {
		return text
	}
	if width <= 1 {
		return lipgloss.NewStyle().MaxWidth(width).Inline(true).Render("…")
	}
	visible := lipgloss.NewStyle().MaxWidth(width - 1).Inline(true).Render(text)
	for lipgloss.Width(visible) > width-1 {
		visible = lipgloss.NewStyle().MaxWidth(lipgloss.Width(visible) - 1).Inline(true).Render(visible)
	}
	return visible + "…"
}

func wordWrapPlain(text string, width int) []string {
	if width <= 0 {
		return []string{text}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	var current strings.Builder
	currentWidth := 0
	for _, word := range words {
		ww := lipgloss.Width(word)
		if current.Len() == 0 {
			current.WriteString(word)
			currentWidth = ww
		} else if currentWidth+1+ww <= width {
			current.WriteByte(' ')
			current.WriteString(word)
			currentWidth += 1 + ww
		} else {
			lines = append(lines, current.String())
			current.Reset()
			current.WriteString(word)
			currentWidth = ww
		}
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines
}

func (m model) rowWrappedAppearance(idx int, description string, done bool, selected bool, rowWidth int, timestamp string) (string, []string) {
	wrapWidth := availableDescriptionWidth(rowWidth, selected, "")
	plainLines := wordWrapPlain(description, wrapWidth)

	if idx == m.animatingDoneIndex && m.animatingDoneFrames > 0 {
		checkbox, _ := m.animatedDoneAppearance(description)
		styled := make([]string, len(plainLines))
		for i, l := range plainLines {
			styled[i] = lipgloss.NewStyle().Foreground(foreground).Render(l)
		}
		return checkbox, styled
	}
	if idx == m.yankAnimatingIndex && m.yankAnimatingFrames > 0 {
		checkbox, _ := m.animatedYankAppearance(description)
		var textStyle lipgloss.Style
		if m.yankAnimatingFrames == 2 {
			textStyle = lipgloss.NewStyle().Foreground(accent).Bold(true)
		} else {
			textStyle = lipgloss.NewStyle().Foreground(foreground)
		}
		styled := make([]string, len(plainLines))
		for i, l := range plainLines {
			styled[i] = textStyle.Render(l)
		}
		return checkbox, styled
	}

	textStyle := lipgloss.NewStyle()
	if selected {
		textStyle = textStyle.Background(background)
	}

	checkbox := openBoxStyle.Render("[ ]")
	var applyStyle func(string) string
	if done {
		boxStyle := doneBoxStyle
		if selected {
			boxStyle = boxStyle.Background(background)
		}
		checkbox = boxStyle.Render("[✓]")
		applyStyle = func(s string) string {
			return textStyle.Foreground(doneColor).Strikethrough(true).Render(s)
		}
	} else {
		if selected {
			checkbox = openBoxStyle.Background(background).Render("[ ]")
		}
		applyStyle = func(s string) string {
			return textStyle.Foreground(foreground).Render(s)
		}
	}

	styled := make([]string, len(plainLines))
	for i, l := range plainLines {
		styled[i] = applyStyle(l)
	}
	return checkbox, styled
}

func renderTimestampText(text string, selected bool) string {
	if text == "" {
		return ""
	}

	style := timestampStyle
	if selected {
		style = style.Background(background)
	}
	return style.Render(text)

}

func rightAlignSpacer(left, right string, width int) string {
	gap := 2
	if width > 0 {
		remaining := width - lipgloss.Width(left) - lipgloss.Width(right)
		if remaining > gap {
			gap = remaining
		}
	}
	if gap < 1 {
		gap = 1
	}
	return strings.Repeat(" ", gap)
}

func (m model) contentWidth() int {
	if m.width <= 0 {
		return 0
	}
	width := m.width - 4
	if width < 0 {
		return 0
	}
	return width
}

func taskTimestampText(item todo, now time.Time) string {
	if item.Done {
		if item.DoneAt.IsZero() {
			return ""
		}
		return "done " + formatRelativeTaskTime(item.DoneAt, now)
	}
	if item.CreatedAt.IsZero() {
		return ""
	}
	return "created " + formatRelativeTaskTime(item.CreatedAt, now)
}

func formatRelativeTaskTime(ts, now time.Time) string {
	if ts.IsZero() {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}

	loc := now.Location()
	ts = ts.In(loc)
	now = now.In(loc)
	if ts.After(now) {
		return ts.Format("15:04")
	}

	if now.Sub(ts) < 24*time.Hour {
		if sameDay(ts, now) {
			return ts.Format("15:04")
		}
		if dayDiff(ts, now) == 1 {
			return "yesterday " + ts.Format("15:04")
		}
	}

	days := dayDiff(ts, now)
	switch {
	case days <= 0:
		return ts.Format("15:04")
	case days == 1:
		return "yesterday"
	case days < 7:
		return "on " + ts.Format("Monday")
	case days < 14:
		return "last week"
	case days < 21:
		return "2 weeks ago"
	case days < 28:
		return "3 weeks ago"
	}

	monthDiff := (now.Year()-ts.Year())*12 + int(now.Month()-ts.Month())
	years := now.Year() - ts.Year()
	if years > 0 {
		if years == 1 {
			return "last year"
		}
		return fmt.Sprintf("%d years ago", years)
	}

	switch {
	case monthDiff <= 0:
		weeks := days / 7
		if weeks <= 1 {
			return "last week"
		}
		return fmt.Sprintf("%d weeks ago", weeks)
	case monthDiff == 1:
		return "last month"
	case monthDiff < 12:
		return "in " + ts.Format("January")
	}

	return "in " + ts.Format("January")
}

func dayDiff(ts, now time.Time) int {
	tsDay := time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, ts.Location())
	nowDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return int(nowDay.Sub(tsDay) / (24 * time.Hour))
}

func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day()
}

func (m model) isEditing() bool {
	return m.editMode != editModeNone
}

func (m model) isEditingNewItem() bool {
	return m.editMode == editModeNewAbove || m.editMode == editModeNewBelow
}

func (m model) isDirectionalNewItemEdit() bool {
	return m.isEditingNewItem() && m.directionalNewItem != 0
}

func (m model) isEditingCurrentIndex(idx int) bool {
	return m.editMode == editModeCurrent && m.editIndex == idx
}

func (m *model) cancelEdit() {
	m.editMode = editModeNone
	m.input = ""
	m.inputCursor = 0
	m.insertAt = -1
	m.editIndex = -1
	m.directionalNewItem = 0
}

func (m *model) insertInput(s string) {
	runes := []rune(m.input)
	insert := []rune(s)
	runes = append(runes[:m.inputCursor], append(insert, runes[m.inputCursor:]...)...)
	m.input = string(runes)
	m.inputCursor += len(insert)
}

func (m *model) backspaceInput() {
	if m.inputCursor == 0 {
		return
	}
	runes := []rune(m.input)
	runes = append(runes[:m.inputCursor-1], runes[m.inputCursor:]...)
	m.input = string(runes)
	m.inputCursor--
}

const doneAnimFrames = 16

func nextCompletionFrame() tea.Cmd {
	return tea.Tick(20*time.Millisecond, func(time.Time) tea.Msg {
		return completionFrameMsg{}
	})
}

func nextYankFrame() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg {
		return yankFrameMsg{}
	})
}

func (m model) animatedYankAppearance(description string) (string, string) {
	yankStyle := lipgloss.NewStyle().Foreground(accent).Bold(true)
	if m.yankAnimatingFrames == 2 {
		return yankStyle.Render("[y]"), yankStyle.Render(description)
	}
	return yankStyle.Render("[y]"), lipgloss.NewStyle().Foreground(foreground).Render(description)
}

func (m *model) yankCurrent() tea.Cmd {
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		return nil
	}
	idx := visible[m.cursor]
	text := m.store.Items[idx].Description
	if err := writeClipboard(text); err != nil {
		return nil
	}
	m.yankAnimatingIndex = idx
	m.yankAnimatingFrames = 2
	return nextYankFrame()
}

func (m *model) pasteFromClipboard() error {
	text, err := readClipboard()
	if err != nil || strings.TrimSpace(text) == "" {
		return nil
	}
	text = strings.TrimSpace(text)
	if err := m.reload(); err != nil {
		return err
	}
	insertAt := m.currentInsertIndex(true)
	m.recordUndo("paste " + quoted(text))
	newItem := todo{Description: text, CreatedAt: time.Now()}
	m.store.Items = append(m.store.Items, todo{})
	copy(m.store.Items[insertAt+1:], m.store.Items[insertAt:])
	m.store.Items[insertAt] = newItem
	if err := saveStore(m.location.Path, m.store); err != nil {
		return err
	}
	m.cursor = m.cursorForIndex(insertAt)
	m.clampCursor()
	return nil
}

func writeClipboard(text string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

func readClipboard() (string, error) {
	out, err := exec.Command("pbpaste").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}

var urlRegexp = regexp.MustCompile(`https?://\S+`)

func extractURLs(text string) []string {
	matches := urlRegexp.FindAllString(text, -1)
	for i, u := range matches {
		matches[i] = strings.TrimRight(u, "])[}>\"'.,;!")
	}
	return matches
}

func (m model) openLinksInCurrent() tea.Cmd {
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		return nil
	}
	idx := visible[m.cursor]
	return openLinksCmd(m.store.Items[idx].Description)
}

func openLinksCmd(description string) tea.Cmd {
	urls := extractURLs(description)
	if len(urls) == 0 {
		return nil
	}
	return func() tea.Msg {
		for _, u := range urls {
			exec.Command("open", u).Start() //nolint:errcheck
		}
		return nil
	}
}

func (m *model) switchScope(mode scopeMode) error {
	if m.location.Local == (mode == scopeLocal) {
		return nil
	}

	dir := m.location.Dir
	if dir == "" {
		var err error
		if dir, err = currentDir(); err != nil {
			return err
		}
	}

	s, location, err := loadStoreAt(m.location.Path, dir, mode)
	if err != nil {
		return err
	}

	m.store = s
	m.location = location
	m.clearHistory()
	m.cursor = 0
	m.animatingDoneIndex = -1
	m.animatingDoneFrames = 0
	m.showAll = !s.HideDoneInTUI
	return nil
}

// removeLocal deletes the folder's section and falls back to the global list.
func (m *model) removeLocal() error {
	if _, err := removeLocalStore(m.location.Path, m.location.listDir()); err != nil {
		return err
	}
	return m.switchScope(scopeGlobal)
}

func (m *model) moveCurrent(delta int) error {
	if err := m.reload(); err != nil {
		return err
	}
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		return nil
	}

	from := visible[m.cursor]
	toCursor := m.cursor + delta
	if toCursor < 0 || toCursor >= len(visible) {
		return nil
	}
	to := visible[toCursor]

	m.recordUndo("move " + quoted(m.store.Items[from].Description))
	m.store.Items[from], m.store.Items[to] = m.store.Items[to], m.store.Items[from]
	if err := saveStore(m.location.Path, m.store); err != nil {
		return err
	}

	m.cursor = toCursor
	return nil
}

func formatStatus(open, done int, scope string, showDone bool) string {
	visibility := "hide done"
	if showDone {
		visibility = "show done"
	}
	return fmt.Sprintf("%d open, %d done • %s • %s", open, done, scope, visibility)
}

func (m model) statusLine() string {
	open := 0
	done := 0
	for _, item := range m.store.Items {
		if item.Done {
			done++
			continue
		}
		open++
	}

	scope := "global"
	if m.location.Local {
		scope = "local"
	}

	status := formatStatus(open, done, scope, m.showAll)
	if !m.location.Local && !m.location.HasLocal && m.location.Dir != "" {
		status += "\nPress ctrl+l to create a local todo list for this folder"
	}
	if m.location.Local && len(m.store.Items) == 0 && !m.confirmRemoveLocal {
		status += "\nLocal list is empty. ctrl+x removes it, ctrl+g shows global."
	}
	if m.confirmRemoveLocal {
		status += "\nRemove this folder's local list and all its todos? Press y to confirm, any other key cancels."
	}
	return status
}

var (
	background = lipgloss.Color("236")
	foreground = lipgloss.Color("252")
	muted      = lipgloss.Color("245")
	accent     = lipgloss.Color("39")
	doneColor  = lipgloss.Color("241")

	titleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("230")).
			Background(accent).
			Padding(0, 1)

	subtitleStyle  = lipgloss.NewStyle().Foreground(muted)
	mutedStyle     = lipgloss.NewStyle().Foreground(muted)
	timestampStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("242"))
	accentStyle    = lipgloss.NewStyle().Foreground(accent).Bold(true)
	openBoxStyle   = lipgloss.NewStyle().Foreground(accent)
	doneBoxStyle   = lipgloss.NewStyle().Foreground(doneColor)
	doneTextStyle  = lipgloss.NewStyle().Foreground(doneColor).Strikethrough(true)
	selectedStyle  = lipgloss.NewStyle().
			Foreground(foreground).
			Background(background)
)

func appStyle(width int) lipgloss.Style {
	style := lipgloss.NewStyle().Padding(1, 2)
	if width > 0 {
		style = style.MaxWidth(width)
	}
	return style
}

func (m *model) commitInput() error {
	if m.overview {
		return m.commitOverviewInput()
	}
	description := strings.TrimSpace(m.input)
	if description == "" {
		return nil
	}
	if err := m.reload(); err != nil {
		return err
	}
	if m.editMode == editModeCurrent && m.editIndex >= 0 && m.editIndex < len(m.store.Items) {
		m.recordUndo("edit " + quoted(description))
		m.store.Items[m.editIndex].Description = description
		if err := saveStore(m.location.Path, m.store); err != nil {
			return err
		}
		m.cancelEdit()
		m.cursor = m.cursorForIndex(m.editIndex)
		m.clampCursor()
		return nil
	}

	newTodo := todo{
		Description: description,
		CreatedAt:   time.Now(),
	}

	insertAt := m.insertAt
	if insertAt < 0 || insertAt > len(m.store.Items) {
		insertAt = len(m.store.Items)
	}

	m.recordUndo("add " + quoted(description))
	m.store.Items = append(m.store.Items, todo{})
	copy(m.store.Items[insertAt+1:], m.store.Items[insertAt:])
	m.store.Items[insertAt] = newTodo
	if err := saveStore(m.location.Path, m.store); err != nil {
		return err
	}

	m.cancelEdit()
	m.cursor = m.cursorForIndex(insertAt)
	m.clampCursor()
	return nil
}

func (m *model) startNewItem(after bool) {
	m.editMode = editModeNewAbove
	if after {
		m.editMode = editModeNewBelow
	}
	m.directionalNewItem = 0
	m.input = ""
	m.inputCursor = 0
	m.editIndex = -1
	m.insertAt = m.currentInsertIndex(after)
}

func (m *model) startDirectionalNewItem(after bool, direction int) {
	m.startNewItem(after)
	m.directionalNewItem = direction
}

func (m *model) startEditCurrent(atEnd bool) {
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		m.startNewItem(true)
		return
	}

	idx := visible[m.cursor]
	m.editMode = editModeCurrent
	m.directionalNewItem = 0
	m.editIndex = idx
	m.insertAt = -1
	m.input = m.store.Items[idx].Description
	m.inputCursor = 0
	if atEnd {
		m.inputCursor = len([]rune(m.input))
	}
}

func (m model) currentInsertIndex(after bool) int {
	visible := m.visibleIndexes()
	if len(m.store.Items) == 0 || len(visible) == 0 {
		return len(m.store.Items)
	}

	idx := visible[m.cursor]
	if after {
		return idx + 1
	}
	return idx
}

func (m model) cursorForIndex(idx int) int {
	visible := m.visibleIndexes()
	for pos, itemIdx := range visible {
		if itemIdx == idx {
			return pos
		}
	}
	if len(visible) == 0 {
		return 0
	}
	if idx >= len(m.store.Items)-1 {
		return len(visible) - 1
	}
	return m.cursor
}

func (m model) insertRow(visible []int) int {
	for row, idx := range visible {
		if m.insertAt <= idx {
			return row
		}
	}
	return len(visible)
}

func (m model) editModeHelp() string {
	switch m.editMode {
	case editModeCurrent:
		return "Editing current item. Enter saves. Esc cancels."
	case editModeNewAbove:
		return "Adding item. Enter saves. Esc cancels."
	case editModeNewBelow:
		return "Adding item. Enter saves. Esc cancels."
	}

	visible := m.visibleIndexes()
	if len(m.store.Items) == 0 || len(visible) == 0 {
		return "Adding item. Enter saves. Esc cancels."
	}
	current := visible[m.cursor]
	if m.insertAt <= current {
		return "Adding item. Enter saves. Esc cancels."
	}
	return "Adding item. Enter saves. Esc cancels."
}

func (m *model) deleteCurrent() error {
	if err := m.reload(); err != nil {
		return err
	}
	visible := m.visibleIndexes()
	if len(visible) == 0 {
		return nil
	}

	idx := visible[m.cursor]
	m.recordUndo("delete " + quoted(m.store.Items[idx].Description))
	m.store.Items = append(m.store.Items[:idx], m.store.Items[idx+1:]...)
	if err := saveStore(m.location.Path, m.store); err != nil {
		return err
	}

	m.clampCursor()
	return nil
}

func (m *model) clearArchived() error {
	if err := m.reload(); err != nil {
		return err
	}
	if open, _ := countTodos(m.store.Items); open == len(m.store.Items) {
		return nil
	}
	m.recordUndo("delete all done")

	items := m.store.Items[:0]
	for _, item := range m.store.Items {
		if item.Done {
			continue
		}
		items = append(items, item)
	}
	m.store.Items = items

	if err := saveStore(m.location.Path, m.store); err != nil {
		return err
	}

	m.clampCursor()
	return nil
}

func (m *model) handleDirectionalEditKey(direction int) (tea.Model, tea.Cmd) {
	if direction == m.directionalNewItem {
		if strings.TrimSpace(m.input) != "" {
			if err := m.commitInput(); err != nil {
				m.err = err
				return *m, tea.Quit
			}
		}
		m.startDirectionalNewItem(direction > 0, direction)
		return *m, nil
	}

	m.cancelEdit()
	return *m, nil
}

var inputInlineStyle = lipgloss.NewStyle().
	Foreground(foreground)

var inputCursorStyle = lipgloss.NewStyle().
	Foreground(foreground).
	Background(accent)

func renderInputRow(input string, cursorPos int, checkbox string, width int) string {
	runes := []rune(input)
	if cursorPos < 0 {
		cursorPos = 0
	}
	if cursorPos > len(runes) {
		cursorPos = len(runes)
	}

	maxWidth := availableDescriptionWidth(width, true, "")

	// Scroll to keep cursor in view; at end-of-text reserve 1 cell for trailing cursor block.
	scrollOffset := 0
	if maxWidth > 0 && cursorPos >= maxWidth {
		scrollOffset = cursorPos - maxWidth + 1
	}

	vis := runes[scrollOffset:]
	if len(vis) > maxWidth {
		vis = vis[:maxWidth]
	}
	rel := cursorPos - scrollOffset

	var text string
	if rel < len(vis) {
		before := inputInlineStyle.Render(string(vis[:rel]))
		cursor := inputCursorStyle.Render(string(vis[rel : rel+1]))
		after := inputInlineStyle.Render(string(vis[rel+1:]))
		text = before + cursor + after
	} else {
		text = inputInlineStyle.Render(string(vis)) + inputCursorStyle.Render(" ")
	}

	return renderSelectedRow(accentStyle.Render("->"), checkbox, text)
}

func renderSelectedRow(cursor, checkbox, text string) string {
	segment := lipgloss.NewStyle().Background(background)
	if checkbox == "" {
		return segment.Render(cursor) + segment.Render("  ") + segment.Render(text)
	}
	return segment.Render(cursor) + segment.Render(" ") + segment.Render(checkbox) + segment.Render(" ") + segment.Render(text)
}
