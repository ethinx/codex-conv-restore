package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"strconv"
	"time"
	"text/tabwriter"

	cli "github.com/urfave/cli/v2"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	ghtml "github.com/yuin/goldmark/renderer/html"
)

type message struct {
	Timestamp time.Time
	Role      string
	SessionID string
	EventType string
	Source    string
	Content   string
	Order     int
}

type loadResult struct {
	Messages   []message
	SourceDesc string
}

func main() {
	app := &cli.App{
		Name:  "restore-conversation",
		Usage: "Restore conversations from codex session files",
		Flags: commonFlags(),
		Action: func(c *cli.Context) error {
			return runRestore(c)
		},
		Commands: []*cli.Command{
			{
				Name:  "list",
				Usage: "List sessions with creation and last message time",
				Flags: listFlags(),
				Action: func(c *cli.Context) error {
					return runList(c)
				},
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		log.Fatal(err)
	}
}

func commonFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "input",
			Value: "codex-root",
			Usage: "Path to codex root, sessions dir, or a single .jsonl file",
		},
		&cli.StringFlag{
			Name:  "output",
			Value: ".",
			Usage: "Output directory for per-session files",
		},
		&cli.StringFlag{
			Name:  "format",
			Value: "html",
			Usage: "Output format: html or markdown",
		},
		&cli.StringFlag{
			Name:  "time-format",
			Value: "2006-01-02 15:04:05 -0700",
			Usage: "Time format for timestamps",
		},
		&cli.StringFlag{
			Name:  "tz",
			Usage: "Optional IANA timezone (e.g. America/Los_Angeles). Defaults to local time",
		},
		&cli.StringFlag{
			Name:  "roles",
			Usage: "Comma-separated roles to include (default: all)",
		},
		&cli.StringFlag{
			Name:  "session",
			Usage: "Restore or list a specific session ID (or substring)",
		},
		&cli.BoolFlag{
			Name:  "list",
			Usage: "(deprecated) Use `list` subcommand instead",
			Hidden: true,
		},
		&cli.BoolFlag{
			Name:  "include-other",
			Value: true,
			Usage: "Include non-message response items (excluding tool calls)",
		},
		&cli.BoolFlag{
			Name:  "include-tool-calls",
			Usage: "Include tool call items (custom_tool_call/custom_tool_call_output/function_call/function_call_output)",
		},
	}
}

func listFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "input",
			Value: "codex-root",
			Usage: "Path to codex root, sessions dir, or a single .jsonl file",
		},
		&cli.StringFlag{
			Name:  "time-format",
			Value: "2006-01-02 15:04:05 -0700",
			Usage: "Time format for timestamps",
		},
		&cli.StringFlag{
			Name:  "tz",
			Usage: "Optional IANA timezone (e.g. America/Los_Angeles). Defaults to local time",
		},
		&cli.StringFlag{
			Name:  "session",
			Usage: "List a specific session ID (or substring/index)",
		},
	}
}

func runRestore(c *cli.Context) error {
	inputRoot, err := inputFromContext(c)
	if err != nil {
		return err
	}
	loc, err := locationFromTZ(c.String("tz"))
	if err != nil {
		return err
	}

	if c.Bool("list") {
		fmt.Fprintln(os.Stderr, "warning: --list is deprecated; use `list` subcommand instead")
		return runList(c)
	}

	roleFilter := parseRoleFilter(c.String("roles"))
	result, err := loadAll(
		inputRoot,
		c.Bool("include-other"),
		c.Bool("include-tool-calls"),
		roleFilter,
		c.String("session"),
	)
	if err != nil {
		return fmt.Errorf("load failed: %w", err)
	}

	format := strings.ToLower(strings.TrimSpace(c.String("format")))
	switch format {
	case "markdown", "md":
		if err := writeMarkdownPerSession(c.String("output"), result, c.String("time-format"), loc); err != nil {
			return fmt.Errorf("write failed: %w", err)
		}
	case "html", "htm":
		if err := writeHTMLPerSession(c.String("output"), result, c.String("time-format"), loc); err != nil {
			return fmt.Errorf("write failed: %w", err)
		}
	default:
		return fmt.Errorf("unsupported format: %s (use markdown or html)", format)
	}
	return nil
}

func runList(c *cli.Context) error {
	inputRoot, err := inputFromContext(c)
	if err != nil {
		return err
	}
	loc, err := locationFromTZ(c.String("tz"))
	if err != nil {
		return err
	}
	if err := listSessions(inputRoot, c.String("session"), c.String("time-format"), loc); err != nil {
		return fmt.Errorf("list failed: %w", err)
	}
	return nil
}

func inputFromContext(c *cli.Context) (string, error) {
	args := c.Args().Slice()
	if len(args) == 0 {
		return c.String("input"), nil
	}
	if len(args) == 1 {
		return args[0], nil
	}
	return "", fmt.Errorf("unexpected extra arguments: %v", args[1:])
}

func locationFromTZ(tzName string) (*time.Location, error) {
	loc := time.Local
	if strings.TrimSpace(tzName) == "" {
		return loc, nil
	}
	loaded, err := time.LoadLocation(tzName)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", tzName, err)
	}
	return loaded, nil
}

var mdRenderer = goldmark.New(
	goldmark.WithExtensions(
		extension.GFM,
		extension.Linkify,
	),
	goldmark.WithRendererOptions(
		ghtml.WithHardWraps(),
	),
)

func parseRoleFilter(raw string) map[string]bool {
	filter := map[string]bool{}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return filter
	}
	for _, part := range strings.Split(trimmed, ",") {
		role := strings.ToLower(strings.TrimSpace(part))
		if role != "" {
			filter[role] = true
		}
	}
	return filter
}

func loadAll(root string, includeOther bool, includeToolCalls bool, roleFilter map[string]bool, sessionFilter string) (loadResult, error) {
	sessionFiles, err := discoverSessionFiles(root)
	if err != nil {
		return loadResult{}, err
	}
	if len(sessionFiles) > 0 {
		sessionFiles, err = selectSessionFiles(sessionFiles, sessionFilter)
		if err != nil {
			return loadResult{}, err
		}
		msgs, err := readSessionFiles(sessionFiles, includeOther, includeToolCalls, roleFilter)
		if err != nil {
			return loadResult{}, err
		}
		if len(msgs) > 0 {
			return loadResult{
				Messages:   msgs,
				SourceDesc: fmt.Sprintf("sessions (%d files)", len(sessionFiles)),
			}, nil
		}
	}

	historyPath := filepath.Join(root, "history.jsonl")
	if info, err := os.Stat(historyPath); err == nil && !info.IsDir() {
		msgs, err := readHistory(historyPath, roleFilter, sessionFilter)
		if err != nil {
			return loadResult{}, err
		}
		return loadResult{
			Messages:   msgs,
			SourceDesc: fmt.Sprintf("history.jsonl (%s)", historyPath),
		}, nil
	}

	return loadResult{}, fmt.Errorf("no session files or history.jsonl found under %s", root)
}

func discoverSessionFiles(root string) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		if strings.HasSuffix(strings.ToLower(root), ".jsonl") {
			return []string{root}, nil
		}
		return nil, fmt.Errorf("input is not a directory or .jsonl file: %s", root)
	}

	sessionsDir := filepath.Join(root, "sessions")
	if info, err := os.Stat(sessionsDir); err == nil && info.IsDir() {
		root = sessionsDir
	}

	var files []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".jsonl") && strings.HasPrefix(name, "rollout-") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

type sessionInfo struct {
	ID        string
	Created   time.Time
	Last      time.Time
	Path      string
	MsgCount  int
}

func listSessions(root string, sessionFilter string, timeFormat string, loc *time.Location) error {
	sessionFiles, err := discoverSessionFiles(root)
	if err != nil {
		return err
	}
	if len(sessionFiles) == 0 {
		fmt.Println("No sessions found.")
		return nil
	}

	filter := strings.TrimSpace(sessionFilter)
	if filter != "" && !isDigits(filter) {
		sessionFiles = filterSessionFiles(sessionFiles, filter)
	}

	infos, err := sortedSessionInfos(sessionFiles)
	if err != nil {
		return err
	}
	if len(infos) == 0 {
		fmt.Println("No sessions found.")
		return nil
	}

	var selected []sessionInfo
	var indices []int
	if isDigits(filter) {
		index, _ := strconv.Atoi(filter)
		if index < 1 || index > len(infos) {
			return fmt.Errorf("session index %d out of range (1-%d)", index, len(infos))
		}
		selected = []sessionInfo{infos[index-1]}
		indices = []int{index}
	} else {
		selected = infos
		indices = make([]int, len(infos))
		for i := range infos {
			indices[i] = i + 1
		}
	}

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "IDX\tSESSION_ID\tCREATED\tLAST_MESSAGE\tMESSAGES\tFILE")
	for i, info := range selected {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%s\n",
			indices[i],
			info.ID,
			formatTime(info.Created, timeFormat, loc),
			formatTime(info.Last, timeFormat, loc),
			info.MsgCount,
			info.Path,
		)
	}
	return w.Flush()
}

func readSessionInfo(path string) (sessionInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return sessionInfo{}, err
	}
	defer file.Close()

	info := sessionInfo{
		ID:   deriveSessionID(path),
		Path: path,
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 50*1024*1024)

	var first time.Time
	var lastAny time.Time
	var lastMsg time.Time

	for scanner.Scan() {
		line := scanner.Bytes()
		var obj map[string]any
		if err := json.Unmarshal(line, &obj); err != nil {
			continue
		}
		lineType := toString(obj["type"])
		ts := parseTimestamp(toString(obj["timestamp"]))
		if !ts.IsZero() {
			if first.IsZero() || ts.Before(first) {
				first = ts
			}
		}

		if lineType == "session_meta" {
			if payload, ok := obj["payload"].(map[string]any); ok {
				if id := toString(payload["id"]); id != "" {
					info.ID = id
				}
				if metaTS := parseTimestamp(toString(payload["timestamp"])); !metaTS.IsZero() {
					info.Created = metaTS
				}
			}
			if info.Created.IsZero() && !ts.IsZero() {
				info.Created = ts
			}
			continue
		}
		if lineType != "response_item" {
			continue
		}
		if !ts.IsZero() && (lastAny.IsZero() || ts.After(lastAny)) {
			lastAny = ts
		}

		payload, ok := obj["payload"].(map[string]any)
		if !ok {
			continue
		}
		payloadType := toString(payload["type"])
		if payloadType == "message" || payloadType == "reasoning" {
			info.MsgCount++
			if !ts.IsZero() && (lastMsg.IsZero() || ts.After(lastMsg)) {
				lastMsg = ts
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return info, err
	}

	if info.Created.IsZero() {
		info.Created = first
	}
	if lastMsg.IsZero() {
		lastMsg = lastAny
	}
	if lastMsg.IsZero() {
		if stat, err := os.Stat(path); err == nil {
			lastMsg = stat.ModTime()
			if info.Created.IsZero() {
				info.Created = stat.ModTime()
			}
		}
	}
	info.Last = lastMsg

	return info, nil
}

func sortedSessionInfos(paths []string) ([]sessionInfo, error) {
	var infos []sessionInfo
	for _, path := range paths {
		info, err := readSessionInfo(path)
		if err != nil {
			log.Printf("skip %s: %v", path, err)
			continue
		}
		infos = append(infos, info)
	}
	if len(infos) == 0 {
		return infos, nil
	}
	sort.SliceStable(infos, func(i, j int) bool {
		li := infos[i].Last
		lj := infos[j].Last
		if li.IsZero() && lj.IsZero() {
			return infos[i].Path < infos[j].Path
		}
		if li.IsZero() {
			return false
		}
		if lj.IsZero() {
			return true
		}
		if li.Equal(lj) {
			return infos[i].Path < infos[j].Path
		}
		return li.Before(lj)
	})
	return infos, nil
}

func readSessionFiles(paths []string, includeOther bool, includeToolCalls bool, roleFilter map[string]bool) ([]message, error) {
	var messages []message
	order := 0
	skipPayloadTypes := map[string]bool{
		"custom_tool_call":      true,
		"custom_tool_call_output": true,
		"function_call":         true,
		"function_call_output":  true,
	}

	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}

		sessionID := deriveSessionID(path)
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 50*1024*1024)

		for scanner.Scan() {
			order++
			line := scanner.Bytes()
			var obj map[string]any
			if err := json.Unmarshal(line, &obj); err != nil {
				log.Printf("skip invalid JSON in %s: %v", path, err)
				continue
			}

			lineType := toString(obj["type"])
			if lineType == "session_meta" {
				if payload, ok := obj["payload"].(map[string]any); ok {
					if id := toString(payload["id"]); id != "" {
						sessionID = id
					}
				}
				continue
			}
			if lineType != "response_item" {
				continue
			}

			payload, ok := obj["payload"].(map[string]any)
			if !ok {
				continue
			}
			payloadType := toString(payload["type"])
			role := toString(payload["role"])
			if role == "" {
				role = payloadType
			}

			if payloadType == "message" {
				content := extractContent(payload["content"])
				if !includeByRole(role, roleFilter) {
					continue
				}
				messages = append(messages, message{
					Timestamp: parseTimestamp(toString(obj["timestamp"])),
					Role:      role,
					SessionID: sessionID,
					EventType: lineType + "/" + payloadType,
					Source:    path,
					Content:   content,
					Order:     order,
				})
				continue
			}

			if payloadType == "reasoning" {
				reasoningRole := role
				if reasoningRole == "reasoning" || reasoningRole == "" {
					reasoningRole = "reasoning"
				}
				if !includeByRole(reasoningRole, roleFilter) {
					continue
				}
				content := extractReasoning(payload)
				if content == "" {
					content = "(empty reasoning)"
				}
				messages = append(messages, message{
					Timestamp: parseTimestamp(toString(obj["timestamp"])),
					Role:      reasoningRole,
					SessionID: sessionID,
					EventType: lineType + "/" + payloadType,
					Source:    path,
					Content:   content,
					Order:     order,
				})
				continue
			}

			if !includeOther {
				continue
			}
			if !includeToolCalls && skipPayloadTypes[payloadType] {
				continue
			}
			if !includeByRole(role, roleFilter) {
				continue
			}
			content := prettyJSON(payload)
			messages = append(messages, message{
				Timestamp: parseTimestamp(toString(obj["timestamp"])),
				Role:      role,
				SessionID: sessionID,
				EventType: lineType + "/" + payloadType,
				Source:    path,
				Content:   content,
				Order:     order,
			})
		}

		if err := scanner.Err(); err != nil {
			file.Close()
			return nil, err
		}
		file.Close()
	}

	return messages, nil
}

func filterSessionFiles(paths []string, sessionFilter string) []string {
	filter := strings.TrimSpace(sessionFilter)
	if filter == "" {
		return paths
	}
	var out []string
	for _, path := range paths {
		if matchSessionPath(path, filter) {
			out = append(out, path)
		}
	}
	return out
}

func selectSessionFiles(paths []string, sessionFilter string) ([]string, error) {
	filter := strings.TrimSpace(sessionFilter)
	if filter == "" {
		return paths, nil
	}
	if isDigits(filter) {
		index, _ := strconv.Atoi(filter)
		if index < 1 {
			return nil, fmt.Errorf("session index must be >= 1")
		}
		infos, err := sortedSessionInfos(paths)
		if err != nil {
			return nil, err
		}
		if index > len(infos) {
			return nil, fmt.Errorf("session index %d out of range (1-%d)", index, len(infos))
		}
		return []string{infos[index-1].Path}, nil
	}
	return filterSessionFiles(paths, filter), nil
}

func matchSessionPath(path string, filter string) bool {
	if filter == "" {
		return true
	}
	filterLower := strings.ToLower(filter)
	id := strings.ToLower(deriveSessionID(path))
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	if id == filterLower || base == filterLower {
		return true
	}
	if strings.Contains(id, filterLower) || strings.Contains(base, filterLower) {
		return true
	}
	return false
}

func matchSessionID(sessionID string, filter string) bool {
	if filter == "" {
		return true
	}
	id := strings.ToLower(strings.TrimSpace(sessionID))
	if id == "" {
		return false
	}
	filterLower := strings.ToLower(strings.TrimSpace(filter))
	if filterLower == "" {
		return true
	}
	if id == filterLower || strings.Contains(id, filterLower) {
		return true
	}
	return false
}

func isDigits(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func deriveSessionID(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if strings.HasPrefix(base, "rollout-") {
		trimmed := strings.TrimPrefix(base, "rollout-")
		if len(trimmed) >= 36 {
			candidate := trimmed[len(trimmed)-36:]
			if looksLikeUUID(candidate) {
				return candidate
			}
		}
	}
	if base != "" {
		return base
	}
	return "unknown"
}

func looksLikeUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	hyphen := 0
	for i, r := range value {
		if r == '-' {
			hyphen++
			continue
		}
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
		if i == 0 {
			continue
		}
	}
	return hyphen == 4
}

func readHistory(path string, roleFilter map[string]bool, sessionFilter string) ([]message, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var messages []message
	order := 0

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	for scanner.Scan() {
		order++
		line := scanner.Bytes()
		var obj struct {
			SessionID string  `json:"session_id"`
			Timestamp float64 `json:"ts"`
			Text      string  `json:"text"`
		}
		if err := json.Unmarshal(line, &obj); err != nil {
			log.Printf("skip invalid history JSON: %v", err)
			continue
		}
		role := "user"
		if !includeByRole(role, roleFilter) {
			continue
		}
		sessionID := obj.SessionID
		if sessionFilter != "" && !matchSessionID(sessionID, sessionFilter) {
			continue
		}
		if sessionID == "" {
			sessionID = "history"
		}
		messages = append(messages, message{
			Timestamp: parseEpoch(obj.Timestamp),
			Role:      role,
			SessionID: sessionID,
			EventType: "history",
			Source:    path,
			Content:   obj.Text,
			Order:     order,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return messages, nil
}

func includeByRole(role string, roleFilter map[string]bool) bool {
	if len(roleFilter) == 0 {
		return true
	}
	normalized := strings.ToLower(strings.TrimSpace(role))
	return roleFilter[normalized]
}

func extractContent(raw any) string {
	if raw == nil {
		return ""
	}
	items, ok := raw.([]any)
	if !ok {
		return fmt.Sprint(raw)
	}
	var parts []string
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			parts = append(parts, fmt.Sprint(item))
			continue
		}
		if text := toString(m["text"]); text != "" {
			parts = append(parts, text)
			continue
		}
		if text := toString(m["input_text"]); text != "" {
			parts = append(parts, text)
			continue
		}
		if text := toString(m["output_text"]); text != "" {
			parts = append(parts, text)
			continue
		}
		parts = append(parts, prettyJSON(m))
	}
	return strings.Join(parts, "\n")
}

func extractReasoning(payload map[string]any) string {
	var parts []string
	if summary, ok := payload["summary"].([]any); ok {
		for _, item := range summary {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if text := toString(m["text"]); text != "" {
				parts = append(parts, text)
			}
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if content := extractContent(payload["content"]); content != "" {
		return content
	}
	return ""
}

func toString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	default:
		return fmt.Sprint(value)
	}
}

func prettyJSON(value any) string {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(b)
}

func parseTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

func parseEpoch(value float64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	seconds := value
	if value > 1e12 {
		return time.UnixMilli(int64(value))
	}
	if value > 1e10 {
		seconds = value / 1000.0
	}
	return time.Unix(int64(seconds), 0)
}

func writeMarkdownPerSession(outputDir string, result loadResult, timeFormat string, loc *time.Location) error {
	if err := ensureOutputDir(outputDir); err != nil {
		return err
	}

	groups, order := groupBySession(result.Messages)
	for _, key := range order {
		msgs := groups[key]
		sort.SliceStable(msgs, func(i, j int) bool {
			ti := msgs[i].Timestamp
			tj := msgs[j].Timestamp
			if ti.Equal(tj) {
				return msgs[i].Order < msgs[j].Order
			}
			if ti.IsZero() {
				return false
			}
			if tj.IsZero() {
				return true
			}
			return ti.Before(tj)
		})

		fileName := fmt.Sprintf("session-%s.md", sanitizeFilename(key))
		filePath := filepath.Join(outputDir, fileName)
		if err := writeMarkdownFile(filePath, key, msgs, result.SourceDesc, timeFormat, loc); err != nil {
			return err
		}
	}

	return nil
}

func writeHTMLPerSession(outputDir string, result loadResult, timeFormat string, loc *time.Location) error {
	if err := ensureOutputDir(outputDir); err != nil {
		return err
	}

	groups, order := groupBySession(result.Messages)
	for _, key := range order {
		msgs := groups[key]
		sort.SliceStable(msgs, func(i, j int) bool {
			ti := msgs[i].Timestamp
			tj := msgs[j].Timestamp
			if ti.Equal(tj) {
				return msgs[i].Order < msgs[j].Order
			}
			if ti.IsZero() {
				return false
			}
			if tj.IsZero() {
				return true
			}
			return ti.Before(tj)
		})

		fileName := fmt.Sprintf("session-%s.html", sanitizeFilename(key))
		filePath := filepath.Join(outputDir, fileName)
		if err := writeHTMLFile(filePath, key, msgs, result.SourceDesc, timeFormat, loc); err != nil {
			return err
		}
	}

	return nil
}

func ensureOutputDir(outputDir string) error {
	if strings.TrimSpace(outputDir) == "" {
		return errors.New("output directory is empty")
	}
	lower := strings.ToLower(strings.TrimSpace(outputDir))
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown") || strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm") {
		return fmt.Errorf("output must be a directory, got file path: %s", outputDir)
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}
	return nil
}

func groupBySession(messages []message) (map[string][]message, []string) {
	groups := map[string][]message{}
	firstTimes := map[string]time.Time{}
	order := map[string]int{}
	index := 0

	for _, msg := range messages {
		key := strings.TrimSpace(msg.SessionID)
		if key == "" {
			key = "unknown"
		}
		if _, ok := order[key]; !ok {
			index++
			order[key] = index
		}
		msg.SessionID = key
		groups[key] = append(groups[key], msg)
		if !msg.Timestamp.IsZero() {
			if first, ok := firstTimes[key]; !ok || first.IsZero() || msg.Timestamp.Before(first) {
				firstTimes[key] = msg.Timestamp
			}
		}
	}

	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		ki := keys[i]
		kj := keys[j]
		ti := firstTimes[ki]
		tj := firstTimes[kj]
		if ti.IsZero() && tj.IsZero() {
			return order[ki] < order[kj]
		}
		if ti.IsZero() {
			return false
		}
		if tj.IsZero() {
			return true
		}
		if ti.Equal(tj) {
			return order[ki] < order[kj]
		}
		return ti.Before(tj)
	})

	return groups, keys
}

func writeMarkdownFile(path string, sessionID string, messages []message, sourceDesc string, timeFormat string, loc *time.Location) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := bufio.NewWriter(file)
	now := time.Now().In(loc).Format(timeFormat)
	fmt.Fprintf(writer, "# Restored Conversation\n\n")
	fmt.Fprintf(writer, "Session: %s\n", sessionID)
	fmt.Fprintf(writer, "Generated: %s\n", now)
	fmt.Fprintf(writer, "Source: %s\n", sourceDesc)
	fmt.Fprintf(writer, "Messages: %d\n\n", len(messages))

	for _, msg := range messages {
		fmt.Fprintln(writer, "---")
		fmt.Fprintf(writer, "Time: %s\n", formatTime(msg.Timestamp, timeFormat, loc))
		fmt.Fprintf(writer, "Role: %s\n", safeRole(msg.Role))
		if msg.SessionID != "" {
			fmt.Fprintf(writer, "Session: %s\n", msg.SessionID)
		}
		if msg.EventType != "" {
			fmt.Fprintf(writer, "Event: %s\n", msg.EventType)
		}
		if msg.Source != "" {
			fmt.Fprintf(writer, "Source: %s\n", msg.Source)
		}
		if msg.Content == "" {
			fmt.Fprintln(writer, "Content: (empty)\n")
			continue
		}

		fmt.Fprintln(writer, "Content:")
		fence := makeFence(msg.Content)
		fmt.Fprintf(writer, "%stext\n", fence)
		writer.WriteString(msg.Content)
		if !strings.HasSuffix(msg.Content, "\n") {
			writer.WriteString("\n")
		}
		fmt.Fprintln(writer, fence)
		fmt.Fprintln(writer)
	}

	return writer.Flush()
}

func writeHTMLFile(path string, sessionID string, messages []message, sourceDesc string, timeFormat string, loc *time.Location) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := bufio.NewWriter(file)
	now := time.Now().In(loc).Format(timeFormat)

	fmt.Fprintln(writer, "<!doctype html>")
	fmt.Fprintln(writer, "<html lang=\"en\">")
	fmt.Fprintln(writer, "<head>")
	fmt.Fprintln(writer, "  <meta charset=\"utf-8\">")
	fmt.Fprintln(writer, "  <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">")
	fmt.Fprintf(writer, "  <title>Session %s</title>\n", html.EscapeString(sessionID))
	fmt.Fprintln(writer, "  <style>")
	fmt.Fprintln(writer, "    :root {")
	fmt.Fprintln(writer, "      --bg: #f8fafc;")
	fmt.Fprintln(writer, "      --panel: #ffffff;")
	fmt.Fprintln(writer, "      --text: #0f172a;")
	fmt.Fprintln(writer, "      --muted: #64748b;")
	fmt.Fprintln(writer, "      --user: #dbeafe;")
	fmt.Fprintln(writer, "      --assistant: #f1f5f9;")
	fmt.Fprintln(writer, "      --reasoning: #fff7ed;")
	fmt.Fprintln(writer, "      --system: #fef3c7;")
	fmt.Fprintln(writer, "      --border: #e2e8f0;")
	fmt.Fprintln(writer, "    }")
	fmt.Fprintln(writer, "    * { box-sizing: border-box; }")
	fmt.Fprintln(writer, "    body { margin: 0; background: var(--bg); color: var(--text); font-family: \"Segoe UI\", \"SF Pro Text\", \"Helvetica Neue\", Arial, sans-serif; }")
	fmt.Fprintln(writer, "    .wrap { max-width: 1280px; margin: 0 auto; padding: 24px 16px 48px; }")
	fmt.Fprintln(writer, "    .header { background: var(--panel); border: 1px solid var(--border); border-radius: 16px; padding: 16px 18px; margin-bottom: 20px; }")
	fmt.Fprintln(writer, "    .header h1 { margin: 0 0 8px 0; font-size: 20px; }")
	fmt.Fprintln(writer, "    .header .meta { color: var(--muted); font-size: 12px; line-height: 1.6; }")
	fmt.Fprintln(writer, "    .message { display: flex; justify-content: flex-start; margin: 12px 0; }")
	fmt.Fprintln(writer, "    .message .bubble { width: 100%; max-width: 100%; padding: 12px 14px; border-radius: 14px; background: var(--assistant); box-shadow: 0 1px 0 rgba(15, 23, 42, 0.05); border: 1px solid transparent; overflow-wrap: anywhere; word-break: break-word; }")
	fmt.Fprintln(writer, "    .message.role-user .bubble { background: var(--user); }")
	fmt.Fprintln(writer, "    .message.role-assistant .bubble { background: var(--assistant); }")
	fmt.Fprintln(writer, "    .message.role-reasoning .bubble { background: var(--reasoning); border: 1px dashed #f59e0b; color: #7c2d12; font-style: italic; }")
	fmt.Fprintln(writer, "    .message.role-system .bubble, .message.role-developer .bubble, .message.role-tool .bubble, .message.role-other .bubble { background: var(--system); border: 1px solid #fde68a; }")
	fmt.Fprintln(writer, "    .message .meta { color: var(--muted); font-size: 11px; margin-bottom: 6px; }")
	fmt.Fprintln(writer, "    .message .content { white-space: pre-wrap; line-height: 1.22; overflow-wrap: anywhere; word-break: break-word; }")
	fmt.Fprintln(writer, "    .message .content p { margin: 0 0 0.15em; }")
	fmt.Fprintln(writer, "    .message .content p:last-child { margin-bottom: 0; }")
	fmt.Fprintln(writer, "    .message .content pre { background: #0b1120; color: #e2e8f0; padding: 10px 12px; border-radius: 10px; overflow-x: auto; margin: 0.25em 0; white-space: pre-wrap; word-break: break-word; }")
	fmt.Fprintln(writer, "    .message .content code { background: rgba(15, 23, 42, 0.08); padding: 0 0.25em; border-radius: 4px; word-break: break-word; }")
	fmt.Fprintln(writer, "    .message .content pre code { background: none; padding: 0; }")
	fmt.Fprintln(writer, "    .message .content blockquote { margin: 0 0 0.4em; padding-left: 12px; border-left: 3px solid #cbd5e1; color: #475569; }")
	fmt.Fprintln(writer, "    .message .content ul, .message .content ol { margin: 0 0 0.2em 1.2em; padding: 0; line-height: 1.14; }")
	fmt.Fprintln(writer, "    .message .content li { margin: 0 0 0.15em; }")
	fmt.Fprintln(writer, "    .message .content li > p { margin: 0 0 0.1em; }")
	fmt.Fprintln(writer, "    .message .content ol + pre, .message .content ul + pre { margin-top: 0.15em; }")
	fmt.Fprintln(writer, "    .message .content li:last-child { margin-bottom: 0; }")
	fmt.Fprintln(writer, "    .message .content table { border-collapse: collapse; width: 100%; margin: 0.4em 0; font-size: 0.92em; }")
	fmt.Fprintln(writer, "    .message .content th, .message .content td { border: 1px solid #e2e8f0; padding: 6px 8px; text-align: left; }")
	fmt.Fprintln(writer, "    .message .content a { color: #1d4ed8; text-decoration: none; }")
	fmt.Fprintln(writer, "    .message .content a:hover { text-decoration: underline; }")
	fmt.Fprintln(writer, "    .message .anchor { margin-left: 8px; color: var(--muted); text-decoration: none; font-size: 11px; }")
	fmt.Fprintln(writer, "    .message .anchor:hover { color: #0f172a; }")
	fmt.Fprintln(writer, "    .message .content.collapsible { position: relative; max-height: calc(30 * 1.32em); overflow: hidden; }")
	fmt.Fprintln(writer, "    .message .content.collapsible.collapsed::after { content: \"\"; position: absolute; left: 0; right: 0; bottom: 0; height: 3em; background: linear-gradient(180deg, rgba(248, 250, 252, 0), rgba(248, 250, 252, 0.9)); }")
	fmt.Fprintln(writer, "    .message .content.collapsible.expanded { max-height: none; }")
	fmt.Fprintln(writer, "    .message .toggle { margin-top: 6px; font-size: 12px; border: 1px solid var(--border); background: #fff; color: #0f172a; padding: 4px 10px; border-radius: 999px; cursor: pointer; }")
	fmt.Fprintln(writer, "    .message .toggle:hover { background: #f1f5f9; }")
	fmt.Fprintln(writer, "    .message .source { color: var(--muted); font-size: 10px; margin-top: 6px; }")
	fmt.Fprintln(writer, "    @media (max-width: 720px) {")
	fmt.Fprintln(writer, "      .message .bubble { width: 100%; }")
	fmt.Fprintln(writer, "    }")
	fmt.Fprintln(writer, "  </style>")
	fmt.Fprintln(writer, "</head>")
	fmt.Fprintln(writer, "<body>")
	fmt.Fprintln(writer, "  <div class=\"wrap\">")
	fmt.Fprintln(writer, "    <div class=\"header\">")
	fmt.Fprintf(writer, "      <h1>Session %s</h1>\n", html.EscapeString(sessionID))
	fmt.Fprintf(writer, "      <div class=\"meta\">Generated: %s</div>\n", html.EscapeString(now))
	fmt.Fprintf(writer, "      <div class=\"meta\">Source: %s</div>\n", html.EscapeString(sourceDesc))
	fmt.Fprintf(writer, "      <div class=\"meta\">Messages: %d</div>\n", len(messages))
	fmt.Fprintln(writer, "    </div>")

	for idx, msg := range messages {
		roleClass := messageCSSClass(msg)
		meta := buildHTMLMeta(msg, timeFormat, loc)
		content := msg.Content
		if content == "" {
			content = "(empty)"
		}
		rendered, err := renderMarkdown(content)
		if err != nil {
			rendered = html.EscapeString(content)
		}
		lineCount := countLines(content)
		msgID := fmt.Sprintf("msg-%d", idx+1)
		contentID := fmt.Sprintf("content-%d", idx+1)
		fmt.Fprintf(writer, "    <div id=\"%s\" class=\"message %s\">\n", msgID, roleClass)
		fmt.Fprintln(writer, "      <div class=\"bubble\">")
		fmt.Fprintf(writer, "        <div class=\"meta\">%s<a class=\"anchor\" href=\"#%s\">#%d</a></div>\n", meta, msgID, idx+1)
		if lineCount > 30 {
			fmt.Fprintf(writer, "        <div id=\"%s\" class=\"content collapsible collapsed\">%s</div>\n", contentID, rendered)
			fmt.Fprintf(writer, "        <button class=\"toggle\" data-target=\"%s\">Show more</button>\n", contentID)
		} else {
			fmt.Fprintf(writer, "        <div class=\"content\">%s</div>\n", rendered)
		}
		if msg.Source != "" {
			fmt.Fprintf(writer, "        <div class=\"source\">%s</div>\n", html.EscapeString(msg.Source))
		}
		fmt.Fprintln(writer, "      </div>")
		fmt.Fprintln(writer, "    </div>")
	}

	fmt.Fprintln(writer, "  </div>")
	fmt.Fprintln(writer, "  <script>")
	fmt.Fprintln(writer, "    document.querySelectorAll('.toggle').forEach(function(btn) {")
	fmt.Fprintln(writer, "      btn.addEventListener('click', function() {")
	fmt.Fprintln(writer, "        var id = btn.getAttribute('data-target');")
	fmt.Fprintln(writer, "        var el = document.getElementById(id);")
	fmt.Fprintln(writer, "        if (!el) { return; }")
	fmt.Fprintln(writer, "        var collapsed = el.classList.toggle('collapsed');")
	fmt.Fprintln(writer, "        el.classList.toggle('expanded', !collapsed);")
	fmt.Fprintln(writer, "        btn.textContent = collapsed ? 'Show more' : 'Show less';")
	fmt.Fprintln(writer, "      });")
	fmt.Fprintln(writer, "    });")
	fmt.Fprintln(writer, "  </script>")
	fmt.Fprintln(writer, "</body>")
	fmt.Fprintln(writer, "</html>")

	return writer.Flush()
}

func formatTime(t time.Time, layout string, loc *time.Location) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.In(loc).Format(layout)
}

func safeRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return "unknown"
	}
	return role
}

func sanitizeFilename(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	return b.String()
}

func makeFence(text string) string {
	maxRun := 0
	current := 0
	for _, r := range text {
		if r == '`' {
			current++
			if current > maxRun {
				maxRun = current
			}
			continue
		}
		current = 0
	}
	if maxRun < 3 {
		maxRun = 3
	}
	return strings.Repeat("`", maxRun+1)
}

func messageCSSClass(msg message) string {
	if isReasoning(msg) {
		return "role-reasoning"
	}
	switch strings.ToLower(strings.TrimSpace(msg.Role)) {
	case "user":
		return "role-user"
	case "assistant":
		return "role-assistant"
	case "system":
		return "role-system"
	case "developer":
		return "role-developer"
	case "tool":
		return "role-tool"
	default:
		return "role-other"
	}
}

func isReasoning(msg message) bool {
	if strings.Contains(strings.ToLower(msg.EventType), "reasoning") {
		return true
	}
	return strings.ToLower(strings.TrimSpace(msg.Role)) == "reasoning"
}

func buildHTMLMeta(msg message, timeFormat string, loc *time.Location) string {
	parts := []string{
		formatTime(msg.Timestamp, timeFormat, loc),
		safeRole(msg.Role),
	}
	if msg.EventType != "" {
		parts = append(parts, msg.EventType)
	}
	return html.EscapeString(strings.Join(parts, " · "))
}

func renderMarkdown(content string) (string, error) {
	var buf bytes.Buffer
	if err := mdRenderer.Convert([]byte(content), &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func countLines(content string) int {
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
}
