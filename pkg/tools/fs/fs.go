package fs

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

// Register adds all filesystem tools to the MCP server.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	registerRead(srv, deps)
	registerWrite(srv, deps)
	registerEdit(srv, deps)
	registerList(srv, deps)
	registerSearch(srv, deps)
	registerManage(srv, deps)
}

type fsReadInput struct {
	Path      string `json:"path" jsonschema:"Absolute or relative path to the file to read"`
	StartLine int    `json:"start_line,omitempty" jsonschema:"1-based start line for text reads (default 1)"`
	EndLine   int    `json:"end_line,omitempty" jsonschema:"1-based inclusive end line for text reads (default start_line + 399)"`
	Encoding  string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64 for binary files (capped at 2MB)"`
}

type fsReadOutput struct {
	Path       string `json:"path"`
	SizeBytes  int64  `json:"size_bytes"`
	TotalLines int    `json:"total_lines,omitempty"`
	StartLine  int    `json:"start_line,omitempty"`
	EndLine    int    `json:"end_line,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Content    string `json:"content"`
}

func imageMIMEType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return ""
	}
}

func registerRead(srv *mcp.Server, deps tools.Dependencies) {
	tools.RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "fs_read",
		Title:       "Read File",
		Description: "Read a text file with line numbers and optional line range, view an image file (.png/.jpg/.webp/.gif) directly as visual ImageContent, or read a binary file as base64.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Read File",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(_ context.Context, in fsReadInput) (*mcp.CallToolResult, error) {
		var out fsReadOutput
		if strings.TrimSpace(in.Path) == "" {
			return nil, errors.New("path is required")
		}
		if err := deps.Policy.CheckPath(in.Path, false); err != nil {
			return nil, err
		}
		absPath, err := filepath.Abs(in.Path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%q is a directory; use fs_list instead", absPath)
		}

		out.Path = absPath
		out.SizeBytes = info.Size()

		// Return local images natively as MCP ImageContent so Gemini can directly view them.
		if mime := imageMIMEType(absPath); mime != "" && !strings.EqualFold(in.Encoding, "base64") {
			if info.Size() > 4*1024*1024 {
				return nil, fmt.Errorf("image is %d bytes (exceeds 4MB image read limit)", info.Size())
			}
			imgBytes, err := os.ReadFile(absPath)
			if err != nil {
				return nil, err
			}
			meta, _ := json.Marshal(map[string]any{
				"path":       absPath,
				"size_bytes": info.Size(),
				"mime_type":  mime,
			})
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{Data: imgBytes, MIMEType: mime},
					&mcp.TextContent{Text: string(meta)},
				},
			}, nil
		}

		if strings.EqualFold(in.Encoding, "base64") {
			if info.Size() > 2*1024*1024 {
				return nil, fmt.Errorf("file is %d bytes (exceeds 2MB base64 read limit)", info.Size())
			}
			b, err := os.ReadFile(absPath)
			if err != nil {
				return nil, err
			}
			out.Content = base64.StdEncoding.EncodeToString(b)
			bOut, _ := json.Marshal(out)
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content:           []mcp.Content{&mcp.TextContent{Text: string(bOut)}},
			}, nil
		}

		f, err := os.Open(absPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		startLine := in.StartLine
		if startLine <= 0 {
			startLine = 1
		}
		endLine := in.EndLine
		if endLine <= 0 {
			endLine = startLine + 399
		}
		if endLine < startLine {
			return nil, errors.New("end_line must be >= start_line")
		}

		maxBytes := deps.Policy.Config().MaxOutputBytes
		var sb strings.Builder
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

		lineNo := 0
		lastIncluded := 0
		for sc.Scan() {
			lineNo++
			if lineNo < startLine {
				continue
			}
			if lineNo > endLine {
				out.Truncated = true
				continue
			}
			formatted := fmt.Sprintf("%d: %s\n", lineNo, sc.Text())
			if sb.Len()+len(formatted) > maxBytes {
				out.Truncated = true
				continue
			}
			sb.WriteString(formatted)
			lastIncluded = lineNo
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}

		out.TotalLines = lineNo
		out.StartLine = startLine
		out.EndLine = lastIncluded
		out.Content = sb.String()
		bOut, _ := json.Marshal(out)
		return &mcp.CallToolResult{
			StructuredContent: out,
			Content:           []mcp.Content{&mcp.TextContent{Text: string(bOut)}},
		}, nil
	})
}

type fsWriteInput struct {
	Path     string `json:"path" jsonschema:"Path to the file to create or overwrite"`
	Content  string `json:"content" jsonschema:"File content to write (UTF-8 text or base64 if encoding=base64)"`
	Encoding string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64"`
	Append   bool   `json:"append,omitempty" jsonschema:"Append to the file instead of overwriting"`
}

type fsWriteOutput struct {
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
}

func registerWrite(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "fs_write",
		Title:       "Write File",
		Description: "Create, overwrite, or append to a file on the host computer. Parent directories are created automatically.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Write File",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(_ context.Context, in fsWriteInput) (fsWriteOutput, error) {
		var out fsWriteOutput
		if strings.TrimSpace(in.Path) == "" {
			return out, errors.New("path is required")
		}
		if err := deps.Policy.CheckPath(in.Path, true); err != nil {
			return out, err
		}
		absPath, err := filepath.Abs(in.Path)
		if err != nil {
			return out, err
		}
		var data []byte
		if strings.EqualFold(in.Encoding, "base64") {
			data, err = base64.StdEncoding.DecodeString(in.Content)
			if err != nil {
				return out, fmt.Errorf("invalid base64 content: %w", err)
			}
		} else {
			data = []byte(in.Content)
		}

		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return out, err
		}

		if in.Append {
			f, err := os.OpenFile(absPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				return out, err
			}
			n, err := f.Write(data)
			closeErr := f.Close()
			if err != nil {
				return out, err
			}
			if closeErr != nil {
				return out, closeErr
			}
			return fsWriteOutput{Path: absPath, BytesWritten: n}, nil
		}

		// Atomic write via temp file in the same directory.
		tmp := absPath + fmt.Sprintf(".tmp-%d", time.Now().UnixNano())
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return out, err
		}
		if err := os.Rename(tmp, absPath); err != nil {
			_ = os.Remove(tmp)
			return out, err
		}
		return fsWriteOutput{Path: absPath, BytesWritten: len(data)}, nil
	})
}

type fsEditInput struct {
	Path       string `json:"path" jsonschema:"Path to the text file to edit"`
	OldText    string `json:"old_text" jsonschema:"Exact existing text snippet to find"`
	NewText    string `json:"new_text" jsonschema:"Replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"If true, replace all occurrences; if false (default), requires old_text to match uniquely"`
}

type fsEditOutput struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
}

func registerEdit(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "fs_edit",
		Title:       "Edit File",
		Description: "Perform an exact search-and-replace edit in a text file without rewriting the entire file.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Edit File",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(_ context.Context, in fsEditInput) (fsEditOutput, error) {
		var out fsEditOutput
		if strings.TrimSpace(in.Path) == "" || in.OldText == "" {
			return out, errors.New("path and old_text are required")
		}
		if err := deps.Policy.CheckPath(in.Path, true); err != nil {
			return out, err
		}
		absPath, err := filepath.Abs(in.Path)
		if err != nil {
			return out, err
		}
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return out, err
		}
		content := string(raw)
		count := strings.Count(content, in.OldText)
		if count == 0 {
			return out, errors.New("old_text not found in file")
		}
		if count > 1 && !in.ReplaceAll {
			return out, fmt.Errorf("old_text matched %d times; provide more surrounding context or set replace_all=true", count)
		}

		updated := strings.ReplaceAll(content, in.OldText, in.NewText)
		if !in.ReplaceAll {
			updated = strings.Replace(content, in.OldText, in.NewText, 1)
			count = 1
		}
		if err := os.WriteFile(absPath, []byte(updated), 0o644); err != nil {
			return out, err
		}
		return fsEditOutput{Path: absPath, Replacements: count}, nil
	})
}

type fsListInput struct {
	Path          string `json:"path" jsonschema:"Directory path to list"`
	Depth         int    `json:"depth,omitempty" jsonschema:"Maximum recursion depth (default 1, max 5)"`
	IncludeHidden bool   `json:"include_hidden,omitempty" jsonschema:"Include dot-prefixed hidden files/folders"`
	Limit         int    `json:"limit,omitempty" jsonschema:"Maximum entries to return (default 200, max 1000)"`
}

type dirEntry struct {
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"mod_time"`
}

type fsListOutput struct {
	Root      string     `json:"root"`
	Entries   []dirEntry `json:"entries"`
	Truncated bool       `json:"truncated,omitempty"`
}

func registerList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "fs_list",
		Title:       "List Directory",
		Description: "List files and subdirectories at a given path with optional recursion depth.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Directory",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(_ context.Context, in fsListInput) (fsListOutput, error) {
		var out fsListOutput
		target := in.Path
		if strings.TrimSpace(target) == "" {
			target = "."
		}
		if err := deps.Policy.CheckPath(target, false); err != nil {
			return out, err
		}
		root, err := filepath.Abs(target)
		if err != nil {
			return out, err
		}
		out.Root = root

		maxDepth := in.Depth
		if maxDepth <= 0 {
			maxDepth = 1
		}
		if maxDepth > 5 {
			maxDepth = 5
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 200
		}
		if limit > 1000 {
			limit = 1000
		}

		errStop := errors.New("limit reached")
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // skip unreadable entries
			}
			if p == root {
				return nil
			}
			if err := deps.Policy.CheckPath(p, false); err != nil {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			depth := strings.Count(rel, string(filepath.Separator)) + 1
			if !in.IncludeHidden && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if depth > maxDepth {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if len(out.Entries) >= limit {
				out.Truncated = true
				return errStop
			}
			info, infoErr := d.Info()
			entry := dirEntry{Path: rel, IsDir: d.IsDir()}
			if infoErr == nil {
				if !d.IsDir() {
					entry.Size = info.Size()
				}
				entry.ModTime = info.ModTime().UTC()
			}
			out.Entries = append(out.Entries, entry)
			if d.IsDir() && depth >= maxDepth {
				return filepath.SkipDir
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, errStop) {
			return out, walkErr
		}
		sort.Slice(out.Entries, func(i, j int) bool {
			return out.Entries[i].Path < out.Entries[j].Path
		})
		return out, nil
	})
}

type fsSearchInput struct {
	Root         string `json:"root" jsonschema:"Root directory to search"`
	FileGlob     string `json:"file_glob,omitempty" jsonschema:"Optional filename glob pattern (e.g. *.go, *.txt)"`
	ContentRegex string `json:"content_regex,omitempty" jsonschema:"Optional regex pattern to search inside text files"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum matches to return (default 100, max 500)"`
}

type searchMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

type fsSearchOutput struct {
	Matches   []searchMatch `json:"matches"`
	Truncated bool          `json:"truncated,omitempty"`
}

func registerSearch(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "fs_search",
		Title:       "Search Files",
		Description: "Search for files by filename glob and/or regex content pattern under a directory.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Search Files",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(_ context.Context, in fsSearchInput) (fsSearchOutput, error) {
		var out fsSearchOutput
		if strings.TrimSpace(in.Root) == "" {
			return out, errors.New("root directory is required")
		}
		if err := deps.Policy.CheckPath(in.Root, false); err != nil {
			return out, err
		}
		root, err := filepath.Abs(in.Root)
		if err != nil {
			return out, err
		}

		var rx *regexp.Regexp
		if in.ContentRegex != "" {
			rx, err = regexp.Compile(in.ContentRegex)
			if err != nil {
				return out, fmt.Errorf("invalid content_regex: %w", err)
			}
		}

		limit := in.Limit
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}

		skipDirs := map[string]bool{".git": true, "node_modules": true, ".venv": true, "vendor": true}
		errStop := errors.New("limit reached")

		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if p != root {
				if err := deps.Policy.CheckPath(p, false); err != nil {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			if d.IsDir() {
				if skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if in.FileGlob != "" {
				ok, mErr := filepath.Match(in.FileGlob, d.Name())
				if mErr != nil || !ok {
					return nil
				}
			}
			if rx == nil {
				if len(out.Matches) >= limit {
					out.Truncated = true
					return errStop
				}
				out.Matches = append(out.Matches, searchMatch{Path: p})
				return nil
			}

			info, infoErr := d.Info()
			if infoErr != nil || info.Size() > 4*1024*1024 {
				return nil // skip huge/binary files
			}
			f, fErr := os.Open(p)
			if fErr != nil {
				return nil
			}

			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 32*1024), 1024*1024)
			lineNo := 0
			hitLimit := false
			for sc.Scan() {
				lineNo++
				line := sc.Text()
				if rx.MatchString(line) {
					if len(out.Matches) >= limit {
						hitLimit = true
						break
					}
					snip := line
					if len(snip) > 200 {
						snip = snip[:200] + "..."
					}
					out.Matches = append(out.Matches, searchMatch{Path: p, Line: lineNo, Snippet: snip})
				}
			}
			_ = f.Close()
			if hitLimit {
				out.Truncated = true
				return errStop
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, errStop) {
			return out, walkErr
		}
		return out, nil
	})
}

type fsManageInput struct {
	Action        string `json:"action" jsonschema:"Operation to perform: mkdir, copy, move, or delete"`
	Path          string `json:"path" jsonschema:"Source or target path"`
	DestPath      string `json:"dest_path,omitempty" jsonschema:"Destination path (required for copy and move)"`
	Recursive     bool   `json:"recursive,omitempty" jsonschema:"Allow recursive directory delete or copy"`
	UseRecycleBin *bool  `json:"use_recycle_bin,omitempty" jsonschema:"Move deleted files to the Recycle Bin or desktop Trash instead of permanently deleting them (default true where supported)"`
}

type fsManageOutput struct {
	Action string `json:"action"`
	Path   string `json:"path"`
	Dest   string `json:"dest,omitempty"`
	Status string `json:"status"`
}

func registerManage(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "fs_manage",
		Title:       "Manage Files and Directories",
		Description: "Create directories, copy, move/rename, or delete files and folders.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Manage Files and Directories",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in fsManageInput) (fsManageOutput, error) {
		action := strings.ToLower(strings.TrimSpace(in.Action))
		if in.Path == "" {
			return fsManageOutput{}, errors.New("path is required")
		}
		absSrc, err := filepath.Abs(in.Path)
		if err != nil {
			return fsManageOutput{}, err
		}

		switch action {
		case "mkdir":
			if err := deps.Policy.CheckPath(absSrc, true); err != nil {
				return fsManageOutput{}, err
			}
			if err := os.MkdirAll(absSrc, 0o755); err != nil {
				return fsManageOutput{}, err
			}
			return fsManageOutput{Action: action, Path: absSrc, Status: "created"}, nil

		case "move":
			if in.DestPath == "" {
				return fsManageOutput{}, errors.New("dest_path is required for move")
			}
			absDst, err := filepath.Abs(in.DestPath)
			if err != nil {
				return fsManageOutput{}, err
			}
			if err := deps.Policy.CheckPathTree(absSrc, true); err != nil {
				return fsManageOutput{}, err
			}
			if err := deps.Policy.CheckPath(absDst, true); err != nil {
				return fsManageOutput{}, err
			}
			if err := os.MkdirAll(filepath.Dir(absDst), 0o755); err != nil {
				return fsManageOutput{}, err
			}
			if err := os.Rename(absSrc, absDst); err != nil {
				return fsManageOutput{}, err
			}
			return fsManageOutput{Action: action, Path: absSrc, Dest: absDst, Status: "moved"}, nil

		case "copy":
			if in.DestPath == "" {
				return fsManageOutput{}, errors.New("dest_path is required for copy")
			}
			absDst, err := filepath.Abs(in.DestPath)
			if err != nil {
				return fsManageOutput{}, err
			}
			if err := deps.Policy.CheckPath(absSrc, false); err != nil {
				return fsManageOutput{}, err
			}
			if err := deps.Policy.CheckPath(absDst, true); err != nil {
				return fsManageOutput{}, err
			}
			if err := copyPath(deps.Policy, absSrc, absDst, in.Recursive); err != nil {
				return fsManageOutput{}, err
			}
			return fsManageOutput{Action: action, Path: absSrc, Dest: absDst, Status: "copied"}, nil

		case "delete":
			if err := deps.Policy.CheckPathTree(absSrc, true); err != nil {
				return fsManageOutput{}, err
			}
			useRecycle := runtime.GOOS == "windows" || runtime.GOOS == "linux"
			if in.UseRecycleBin != nil {
				useRecycle = *in.UseRecycleBin
			}
			if useRecycle {
				if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
					return fsManageOutput{}, errors.New("Recycle Bin/Trash deletion is not supported on this platform")
				}
				if err := deps.Platform.RecyclePath(ctx, absSrc); err != nil {
					return fsManageOutput{}, err
				}
				status := "trashed"
				if runtime.GOOS == "windows" {
					status = "recycled"
				}
				return fsManageOutput{Action: action, Path: absSrc, Status: status}, nil
			}
			if in.Recursive {
				if err := os.RemoveAll(absSrc); err != nil {
					return fsManageOutput{}, err
				}
			} else {
				if err := os.Remove(absSrc); err != nil {
					return fsManageOutput{}, err
				}
			}
			return fsManageOutput{Action: action, Path: absSrc, Status: "deleted"}, nil

		default:
			return fsManageOutput{}, fmt.Errorf("unsupported action %q: must be mkdir, copy, move, or delete", in.Action)
		}
	})
}

func copyPath(pol *policy.Engine, src, dst string, recursive bool) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyFile(src, dst, info.Mode())
	}
	if !recursive {
		return errors.New("source is a directory; set recursive=true to copy directories")
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := pol.CheckPath(p, false); err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if err := pol.CheckPath(target, true); err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return copyFile(p, target, fi.Mode())
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in)
	closeErr := out.Close()
	if cpErr != nil {
		return cpErr
	}
	return closeErr
}
