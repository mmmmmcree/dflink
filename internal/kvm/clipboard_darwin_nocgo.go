//go:build darwin && !cgo

package kvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const darwinClipboardTimeout = 1500 * time.Millisecond

type darwinClipboard struct{}

// NewClipboard uses macOS pbpaste/pbcopy with explicit UTF-8 locale and stdin JXA file lists.
func NewClipboard() Clipboard { return &darwinClipboard{} }

func darwinUTF8Env() []string {
	return append(os.Environ(), "LC_CTYPE=UTF-8")
}

func (d *darwinClipboard) ReadText() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pbpaste")
	cmd.Env = darwinUTF8Env()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (d *darwinClipboard) WriteText(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pbcopy")
	cmd.Env = darwinUTF8Env()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, _ = stdin.Write([]byte(text))
	_ = stdin.Close()
	return cmd.Wait()
}

const jxaReadFilesScript = `
ObjC.import('AppKit');
var pb = $.NSPasteboard.generalPasteboard;
var items = pb.pasteboardItems;
var out = [];
if (items) {
  var n = items.count;
  for (var i = 0; i < n; i++) {
    var u = items.objectAtIndex(i).stringForType($.NSPasteboardTypeFileURL);
    if (u) {
      var nsurl = $.NSURL.URLWithString(u);
      if (nsurl) {
        var fp = nsurl.filePathURL;
        if (fp && fp.path) {
          out.push(ObjC.unwrap(fp.path));
        }
      }
    }
  }
}
JSON.stringify(out);
`

const jxaWriteFilesScript = `
ObjC.import('AppKit');
ObjC.import('Foundation');
var data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
var raw = $.NSString.alloc.initWithDataEncoding(data, $.NSUTF8StringEncoding);
var paths = raw ? JSON.parse(ObjC.unwrap(raw)) : [];
var arr = $.NSMutableArray.array;
for (var i = 0; i < paths.length; i++) {
  var u = $.NSURL.fileURLWithPath(paths[i]);
  if (u) arr.addObject(u);
}
if (arr.count > 0) {
  var pb = $.NSPasteboard.generalPasteboard;
  pb.clearContents;
  if (!pb.writeObjects(arr)) {
    throw new Error('NSPasteboard writeObjects failed');
  }
}
`

func (d *darwinClipboard) ReadFiles() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", jxaReadFilesScript)
	cmd.Env = darwinUTF8Env()
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal(trimmed, &paths); err != nil {
		return nil, err
	}
	return paths, nil
}

func (d *darwinClipboard) WriteFiles(paths []string) error {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		cleaned = append(cleaned, filepath.Clean(p))
	}
	if len(cleaned) == 0 {
		return errors.New("no file paths to write to clipboard")
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", jxaWriteFilesScript)
	cmd.Env = darwinUTF8Env()
	cmd.Stdin = bytes.NewReader(raw)
	return cmd.Run()
}
