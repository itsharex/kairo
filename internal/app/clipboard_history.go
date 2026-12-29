package app

import (
	"context"
	"fmt"
	"image"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/markdown"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
	"github.com/xkrfer/kairo/internal/bridge"
	"github.com/xkrfer/kairo/internal/capture"
	clip "github.com/xkrfer/kairo/internal/clipboard"
	"github.com/xkrfer/kairo/internal/i18n"
	"github.com/xkrfer/kairo/internal/layout"
	"github.com/xkrfer/kairo/internal/notification"
	"github.com/xkrfer/kairo/internal/spacing"
)

const clipboardPageSize = 20
const historyPreviewMaxEdge = 960

// --- watcher plumbing ----------------------------------------------------

type clipboardService struct {
	store     *clip.Store
	filter    *clip.Filter
	suppress  *clip.Suppressor
	indexer   *imageTextIndexer
	frontmost func() int32
	write     func(clip.Entry, bool) error // (entry, textOnly)
	paste     func(int32) bridge.HistoryPasteResult
	sample    func() (bridge.ClipboardSamplePayload, bool, error)
	toast     func(string)
	started   atomic.Bool
}

func (svc *clipboardService) pollOnce() {
	if svc == nil || svc.store == nil || svc.filter == nil || !svc.filter.Enabled() {
		return
	}
	p, changed, err := svc.sample()
	if err != nil || !changed || p.Suppressed || p.Internal || p.Kind == "" {
		return
	}
	if svc.suppress != nil && svc.suppress.ShouldDrop(p.ChangeCount) {
		return
	}
	sample := clip.Sample{
		Text:       p.Text,
		URLs:       p.URLs,
		Types:      p.Types,
		SourceApp:  p.SourceApp,
		SourceName: p.SourceName,
		Internal:   p.Internal,
	}
	switch p.Kind {
	case "image":
		sample.Kind = clip.KindImage
		sample.ImagePNG = p.DecodeSampleImageBase64()
	case "file":
		// Local file copies are intentionally excluded from unified history.
		return
	default:
		sample.Kind = clip.KindText
	}
	if !svc.filter.Accept(sample) {
		return
	}
	if entry, ok := svc.store.Add(sample); ok && entry.Kind == clip.KindImage && !entry.TextIndexed && svc.indexer != nil {
		svc.indexer.Enqueue(entry.ID)
	}
}

func (svc *clipboardService) startWatcher(ctx context.Context) {
	if !svc.started.CompareAndSwap(false, true) {
		return
	}
	go func() {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				svc.pollOnce()
			}
		}
	}()
}

// --- coordinator wiring --------------------------------------------------

func (c *Coordinator) initClipboardHistory(cfg Config) {
	if c.clipSvc != nil {
		return
	}
	key, err := ClipboardKey()
	if err != nil {
		return
	}
	dir, err := ClipboardDir()
	if err != nil {
		return
	}
	store, err := clip.NewStore(clip.Options{
		Dir:        dir,
		Key:        key,
		MaxEntries: cfg.ClipboardHistory.MaxEntries,
		MaxAgeDays: cfg.ClipboardHistory.MaxAgeDays,
	})
	if err != nil {
		return
	}
	svc := &clipboardService{
		store:     store,
		filter:    clip.NewFilter(cfg.ClipboardHistory.IgnoreApps),
		suppress:  &clip.Suppressor{},
		frontmost: func() int32 { return bridge.FrontmostPID(c.ctx) },
		sample:    func() (bridge.ClipboardSamplePayload, bool, error) { return bridge.ClipboardSampleHistory(c.ctx) },
		paste:     func(pid int32) bridge.HistoryPasteResult { return bridge.PasteToPID(c.ctx, pid) },
		toast: func(msg string) {
			bridge.ShowToast(0, msg, false)
		},
	}
	svc.indexer = newImageTextIndexer(store, bridge.RecognizeImage, func() {
		if c.clipWindow != nil && c.clipState != nil && strings.TrimSpace(c.clipState.query.Peek()) != "" {
			c.notifyHistoryUpdated()
		}
	})
	svc.write = func(e clip.Entry, textOnly bool) error {
		return c.writeHistoryEntry(e, textOnly, svc)
	}
	if !cfg.ClipboardHistory.Enabled {
		svc.filter.SetEnabled(false)
	}
	c.clipSvc = svc
	if c.ctx != nil && cfg.ClipboardHistory.Enabled {
		svc.startWatcher(c.ctx)
		svc.indexer.Start(c.ctx)
	}
}

func (c *Coordinator) applyClipboardConfig(cfg Config) {
	if c.clipSvc == nil {
		c.initClipboardHistory(cfg)
		return
	}
	c.clipSvc.filter.SetIgnore(cfg.ClipboardHistory.IgnoreApps)
	wasEnabled := c.clipSvc.filter.Enabled()
	c.clipSvc.filter.SetEnabled(cfg.ClipboardHistory.Enabled)
	c.clipSvc.store.Configure(cfg.ClipboardHistory.MaxEntries, cfg.ClipboardHistory.MaxAgeDays)
	if cfg.ClipboardHistory.Enabled && !wasEnabled && c.ctx != nil {
		// Poller checks Enabled() each tick; restarting is a safety net.
		c.clipSvc.startWatcher(c.ctx)
		if c.clipSvc.indexer != nil {
			c.clipSvc.indexer.Start(c.ctx)
		}
	}
}

// ClipboardStore exposes the store for settings (clear) operations.
func (c *Coordinator) ClipboardStore() *clip.Store {
	if c == nil {
		return nil
	}
	return c.clipSvcStore()
}

func (c *Coordinator) clipSvcStore() *clip.Store {
	if c.clipSvc == nil {
		return nil
	}
	return c.clipSvc.store
}

// ClearClipboardHistory empties history, optionally keeping pinned entries.
func (c *Coordinator) ClearClipboardHistory(keepPinned bool) {
	if c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	c.clipSvc.store.Clear(keepPinned)
	c.notifyHistoryUpdated()
}

func (c *Coordinator) writeHistoryEntry(e clip.Entry, textOnly bool, svc *clipboardService) error {
	var req bridge.HistoryWriteRequest
	switch e.Kind {
	case clip.KindImage:
		if textOnly {
			req = bridge.HistoryWriteRequest{Kind: "text", Text: e.Text}
			if req.Text == "" {
				req.Text = e.SourceName
			}
		} else {
			req = bridge.EncodeHistoryWritePNG(svc.store.ImagePNG(e.BlobHash))
		}
	case clip.KindRecording:
		if textOnly || e.FilePath == "" {
			req = bridge.HistoryWriteRequest{Kind: "text", Text: e.FilePath}
		} else {
			u := (&url.URL{Scheme: "file", Path: e.FilePath}).String()
			req = bridge.HistoryWriteRequest{Kind: "file", URLs: []string{u}}
		}
	case clip.KindFile:
		if textOnly {
			req = bridge.HistoryWriteRequest{Kind: "text", Text: strings.Join(e.URLs, "\n")}
		} else {
			req = bridge.HistoryWriteRequest{Kind: "file", URLs: e.URLs}
		}
	default:
		text := e.Text
		if text == "" && len(e.Barcodes) > 0 {
			text = strings.Join(e.Barcodes, "\n")
		}
		req = bridge.HistoryWriteRequest{Kind: "text", Text: text}
	}
	if err := bridge.ClipboardHistoryWrite(c.ctx, req); err != nil {
		return err
	}
	if svc != nil && svc.store != nil {
		svc.store.Touch(e.ID)
	}
	return nil
}

// --- panel ---------------------------------------------------------------

type clipboardPanelState struct {
	query        *ui.Signal[string]
	filter       *ui.Signal[string]
	selected     *ui.Signal[int]
	rev          *ui.Signal[int]
	shown        *ui.Signal[int]
	showOriginal *ui.Signal[bool]
	listScroll   *ui.ScrollState
	entries      []clip.Entry
	checkedIDs   []string // ordered image entry IDs checked for batch actions in Screenshots tab
}

// bridgeFrontmostPIDForTest is a test seam for recordFrontPID.
var bridgeFrontmostPIDForTest = func(ctx context.Context) int32 {
	return bridge.FrontmostPID(ctx)
}

// recordFrontPID updates the paste target, ignoring Kairo itself.
func (c *Coordinator) recordFrontPID() {
	if pid := bridgeFrontmostPIDForTest(c.ctx); pid != 0 && int(pid) != myPID() {
		c.clipFrontPID = pid
	}
}

func myPID() int {
	return os.Getpid()
}

// ShowClipboardHistory opens (or focuses) the unified History panel on the cursor display.
func (c *Coordinator) ShowClipboardHistory() {
	c.ShowHistoryTab("all")
}

// ShowHistoryTab opens (or focuses) the unified History panel switched to tab.
func (c *Coordinator) ShowHistoryTab(tab string) {
	if tab == "" {
		tab = "all"
	}
	c.initClipboardHistory(c.Config())
	c.selectionGen.Add(1)
	c.recordFrontPID()
	if c.panel != nil {
		c.panel.Hide()
	}
	// Sample clipboard asynchronously so a large image currently on NSPasteboard
	// never blocks opening the History panel on the main thread.
	if c.clipSvc != nil && c.clipSvc.store != nil {
		svc := c.clipSvc
		go func() {
			before := len(svc.store.Entries())
			svc.pollOnce()
			if len(svc.store.Entries()) != before {
				c.notifyHistoryUpdated()
			}
		}()
	}
	const panelW, panelH = 840, 520
	if c.clipWindow != nil {
		if c.clipState != nil {
			if c.clipState.filter.Peek() != tab {
				c.clipState.filter.Set(tab)
				c.clipState.selected.Set(0)
				c.clipState.shown.Set(clipboardPageSize)
				c.clipState.showOriginal.Set(false)
			}
		}
		if pos := centeredPosition(panelW, panelH); pos != nil {
			c.clipWindow.SetPosition(pos.X, pos.Y)
		}
		c.refreshClipboardPanel()
		c.clipWindow.Show()
		c.clipWindow.Focus()
		return
	}

	tr := c.bundle.TNow
	var w *mygo.Window
	st := &clipboardPanelState{
		query:        ui.NewSignal(""),
		filter:       ui.NewSignal(tab),
		selected:     ui.NewSignal(0),
		rev:          ui.NewSignal(0),
		shown:        ui.NewSignal(clipboardPageSize),
		showOriginal: ui.NewSignal(false),
		listScroll:   ui.NewScrollState(),
	}
	c.clipState = st
	pos := centeredPosition(panelW, panelH)
	content := c.clipboardHistoryView(st, tr, func() {
		if w != nil {
			w.Hide()
		}
	}, func() {
		c.dismissClipboardPanel()
	})
	w = mygo.NewWindow(mygo.WindowOptions{
		Title:           tr(i18n.ClipboardHistory),
		Width:           panelW,
		Height:          panelH,
		Frameless:       true,
		Transparent:     true,
		Vibrancy:        mygo.VibrancyPopover,
		Panel:           true,
		CornerRadius:    16,
		DisableResize:   true,
		Hidden:          true,
		BackgroundColor: "#00000000",
		Position:        pos,
		Content:         ui.View(content),
	})
	bridge.ConfigureResultWindow(w.NativeHandle(), false)
	c.clipWindow = w
	w.OnClosed(func() {
		if c.clipWindow == w {
			c.clipWindow = nil
			c.clipState = nil
		}
	})
	w.OnBlur(func() {
		w.Hide()
	})
	c.refreshClipboardPanel()
	w.Show()
	w.Focus()
}

func centeredPosition(width, height int) *mygo.Point {
	d := mygo.Screen.DisplayNearestPoint(mygo.Screen.CursorScreenPoint())
	b := d.WorkArea
	x := b.X + (b.Width-width)/2
	y := b.Y + (b.Height-height)/2
	if x < b.X {
		x = b.X
	}
	if y < b.Y {
		y = b.Y
	}
	return &mygo.Point{X: x, Y: y}
}

func (c *Coordinator) refreshClipboardPanel() {
	st := c.clipState
	if st == nil || c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	st.entries = c.clipSvc.store.Search(st.filter.Peek(), st.query.Peek())
	if len(st.checkedIDs) > 0 {
		present := make(map[string]struct{}, len(st.entries))
		for _, e := range st.entries {
			if e.Kind == clip.KindImage {
				present[e.ID] = struct{}{}
			}
		}
		st.checkedIDs = slices.DeleteFunc(st.checkedIDs, func(id string) bool {
			_, ok := present[id]
			return !ok
		})
	}
	if st.selected.Peek() >= len(st.entries) && len(st.entries) > 0 {
		st.selected.Set(len(st.entries) - 1)
	}
	st.rev.Set(st.rev.Peek() + 1)
}

func (c *Coordinator) dismissClipboardPanel() {
	if c.clipWindow != nil {
		c.clipWindow.Hide()
	}
}

func (c *Coordinator) clipboardActivate(textOnly, paste bool) {
	st := c.clipState
	if st == nil || len(st.entries) == 0 {
		return
	}
	idx := st.selected.Peek()
	if idx < 0 || idx >= len(st.entries) {
		return
	}
	entry := st.entries[idx]
	c.activateClipboardEntry(entry, textOnly, paste)
}

func (c *Coordinator) activateClipboardEntry(entry clip.Entry, textOnly, paste bool) {
	if c.clipSvc == nil {
		return
	}
	svc := c.clipSvc
	if svc.suppress != nil {
		svc.suppress.Begin()
		defer svc.suppress.End()
	}
	if err := svc.write(entry, textOnly); err != nil {
		c.dismissClipboardPanel()
		return
	}
	// write() already touched the entry (no duplicate created).
	// Paste + toast run off the main thread: the native paste path
	// sleeps (usleep) and must not block focus handoff.
	c.dismissClipboardPanel()
	frontPID := c.clipFrontPID
	tr := c.bundle.TNow
	go func() {
		if !paste {
			svc.toast(tr(i18n.ClipboardCopied))
			return
		}
		if svc.paste(frontPID) == bridge.HistoryPasteDegraded {
			svc.toast(tr(i18n.ClipboardPasteHint))
		}
	}()
}

func (c *Coordinator) loadHistoryImagesByIDs(ids []string) []*image.NRGBA {
	if len(ids) == 0 || c.clipSvc == nil || c.clipSvc.store == nil {
		return nil
	}
	out := make([]*image.NRGBA, 0, len(ids))
	for _, id := range ids {
		e, ok := c.clipSvc.store.Entry(id)
		if !ok || e.Kind != clip.KindImage || e.BlobHash == "" {
			continue
		}
		if img := c.clipSvc.store.Image(e.BlobHash); img != nil {
			out = append(out, img)
		}
	}
	return out
}

func (c *Coordinator) checkedHistoryImages(st *clipboardPanelState) []*image.NRGBA {
	if st == nil {
		return nil
	}
	return c.loadHistoryImagesByIDs(st.checkedIDs)
}

func (c *Coordinator) openHistoryURL(raw string) {
	if !bridge.IsAllowedWebURL(raw) {
		return
	}
	go func() {
		if err := bridge.OpenURL(c.ctx, raw); err != nil {
			c.reportStatusKey(i18n.TrayStatusActionFailed)
		}
	}()
}

func (c *Coordinator) clipboardHistoryView(st *clipboardPanelState, tr func(i18n.Key) string, cancel, hide func()) func() {
	if st.showOriginal == nil {
		st.showOriginal = ui.NewSignal(false)
	}
	return func() {
		theme.Apply()
		tk := theme.TokensOf()
		isChinese := tr(i18n.ClipboardAll) == "全部"
		zhEn := func(zh, en string) string {
			if isChinese {
				return zh
			}
			return en
		}
		accent := s.Hex("#2B7CFF")
		accentHover := s.Hex("#1A66E8")
		pinColor := s.Hex("#D97706")
		dangerFg := s.Hex("#E5484D")
		shellBg := s.RGBA(250, 251, 253, 0.95)
		shellRim := s.RGBA(15, 23, 42, 0.09)
		cardBg := s.RGBA(255, 255, 255, 0.98)
		cardSelBg := s.Hex("#EEF5FF")
		cardRim := s.RGBA(15, 23, 42, 0.08)
		pillBg := s.Hex("#F2F4F8")
		pillHover := s.Hex("#E6EAF0")
		if tk.Dark {
			accent = s.Hex("#0A84FF")
			accentHover = s.Hex("#2E96FF")
			pinColor = s.Hex("#FBBF24")
			dangerFg = s.Hex("#FF6961")
			shellBg = s.RGBA(28, 30, 35, 0.92)
			shellRim = s.RGBA(255, 255, 255, 0.14)
			cardBg = s.RGBA(40, 42, 48, 0.94)
			cardSelBg = s.Hex("#1A2942")
			cardRim = s.RGBA(255, 255, 255, 0.10)
			pillBg = s.RGBA(255, 255, 255, 0.07)
			pillHover = s.RGBA(255, 255, 255, 0.13)
		}

		toggleCheck := func(id string) {
			if idx := slices.Index(st.checkedIDs, id); idx >= 0 {
				st.checkedIDs = slices.Delete(st.checkedIDs, idx, idx+1)
			} else if len(st.checkedIDs) < 10 {
				st.checkedIDs = append(st.checkedIDs, id)
			}
			st.rev.Set(st.rev.Peek() + 1)
		}

		move := func(delta int) {
			n := len(st.entries)
			if n == 0 {
				return
			}
			next := st.selected.Peek() + delta
			if next < 0 {
				next = 0
			}
			if next >= n {
				next = n - 1
			}
			st.selected.Set(next)
			st.showOriginal.Set(false)
			if next+1 > st.shown.Peek() {
				st.shown.Set(next + 1)
			}
			st.rev.Set(st.rev.Peek() + 1)
			if st.listScroll != nil {
				st.listScroll.ScrollTo(0, float32(next*54))
			}
		}
		pick := func(textOnly, paste bool) { c.clipboardActivate(textOnly, paste) }
		ui.Shortcut(0, ui.KeyUp, func() { move(-1) })
		ui.Shortcut(0, ui.KeyDown, func() { move(1) })
		ui.Shortcut(0, ui.KeyEscape, hide)
		ui.Shortcut(0, ui.KeyEnter, func() { pick(false, true) })
		ui.Shortcut(ui.Shift, ui.KeyEnter, func() { pick(true, true) })
		ui.Shortcut(ui.Cmd, ui.KeyC, func() { pick(false, false) })
		ui.Shortcut(ui.Cmd, ui.KeyS, func() {
			if len(st.entries) == 0 {
				return
			}
			idx := st.selected.Peek()
			if idx < 0 || idx >= len(st.entries) {
				return
			}
			e := st.entries[idx]
			c.clipboardTogglePin(e.ID, !e.Pinned)
		})
		ui.Shortcut(ui.Cmd, ui.KeyBackspace, func() { c.clipboardDeleteSelected() })
		digitKeys := []ui.Key{ui.Key1, ui.Key2, ui.Key3, ui.Key4, ui.Key5, ui.Key6, ui.Key7, ui.Key8, ui.Key9}
		for i, key := range digitKeys {
			i := i
			ui.Shortcut(ui.Cmd, key, func() { c.clipboardDirectPick(i) })
		}

		filters := []struct {
			value string
			key   i18n.Key
		}{
			{"all", i18n.ClipboardAll},
			{"pinned", i18n.ClipboardPinned},
			{"text", i18n.ClipboardText},
			{"image", i18n.HistoryTabScreenshot},
			{"ocr", i18n.HistoryTabOCR},
			{"translate", i18n.HistoryTabTranslate},
			{"speech", i18n.HistoryTabSpeech},
			{"recording", i18n.HistoryTabRecording},
			{"ai", i18n.HistoryTabAI},
		}

		smallActionBtn := func(svg *ui.SVG, label string, onClick func()) {
			ui.ButtonBase().Label(label).Style(
				s.Height(26), s.Padding(0, 8), s.Radius(7),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
				s.Background(pillBg), s.BorderWidth(1), s.BorderColor(cardRim),
				s.TextColor(tk.Text), s.Cursor(s.CursorPointer),
				s.Hover(s.Background(pillHover)),
				s.Pressed(s.Scale(0.96)),
			).OnClick(onClick).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
					if svg != nil {
						ui.Icon(svg).Style(s.FontSize(12.5), s.NoShrink(true))
					}
					ui.Text(label).Style(s.FontSize(11.5), s.FontWeight(500), s.SingleLine(true))
				})
			})
		}

		joinChecked := func(across bool) {
			ids := slices.Clone(st.checkedIDs)
			if len(ids) < 2 {
				return
			}
			c.dismissClipboardPanel()
			go func() {
				imgs := c.loadHistoryImagesByIDs(ids)
				if len(imgs) < 2 {
					return
				}
				img := joinImages(imgs, across, c.Config().Capture.HistoryMiB<<20)
				if img == nil {
					message := tr(i18n.ShelfFull)
					bridge.ShowToast(0, message, true)
					c.addNotification(message, notification.Action{Label: tr(i18n.ClipboardHistory), Run: func() { c.ShowHistoryTab("image") }})
					return
				}
				c.recordScreenshotHistory(img, "join")
				mygo.RunOnMain(func() { c.pinCentered(img) })
			}()
		}

		ui.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill),
			s.Radius(16), s.Overflow(s.Clip),
			s.Background(shellBg),
			s.BorderWidth(1), s.BorderColor(shellRim),
		).Children(func() {
			// Header: icon + title + close.
			ui.Row().DragWindow().Style(
				s.Width(s.Fill), s.Height(46), s.Padding(0, spacing.Panel), s.Gap(8),
				s.Align(s.Center), s.NoShrink(true),
			).Children(func() {
				ui.Box().Style(
					s.Width(24), s.Height(24), s.Radius(7),
					s.Align(s.Center), s.Justify(s.Center),
					s.Background(accent.Alpha(0.12)), s.NoShrink(true),
				).Children(func() {
					ui.Icon(lucide.History()).Style(s.FontSize(13.5), s.TextColor(accent))
				})
				ui.Text(tr(i18n.ClipboardHistory)).Style(
					s.FontSize(13.5), s.FontWeight(600), s.TextColor(tk.Text), s.SingleLine(true),
				)
				ui.Box().Style(s.Grow(1))
				closeBtn := ui.ButtonBase().Label(tr(i18n.PanelClose)).Style(
					s.Width(28), s.Height(28), s.Radius(7),
					s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
					s.TextColor(tk.TextSecondary), s.Cursor(s.CursorPointer),
					s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
					s.Pressed(s.Scale(0.95)),
				).OnClick(hide).Children(func() {
					ui.Icon(lucide.X()).Style(s.FontSize(14))
				})
				_ = closeBtn
			})

			// Search.
			ui.Box().Style(s.Width(s.Fill), s.Padding(0, spacing.Panel, spacing.Related, spacing.Panel)).Children(func() {
				sig := st.query
				ui.Watch(sig.Get, func(_, _ string) {
					st.selected.Set(0)
					st.shown.Set(clipboardPageSize)
					st.showOriginal.Set(false)
					c.refreshClipboardPanel()
				})
				search := field.SearchBar(sig, field.SearchBarProps{
					Placeholder: tr(i18n.ClipboardSearch),
					Size:        theme.Small,
				}).Style(s.Width(s.Fill)).AutoFocus()
				search.OnKey(func(ev ui.KeyEvent) bool {
					if ev.Key == ui.KeyBackspace && ev.Mods == ui.Cmd {
						c.clipboardDeleteSelected()
						return true
					}
					return false
				})
			})

			// Single-row compact filter tabs.
			ui.Row().Style(
				s.Width(s.Fill), s.Padding(0, spacing.Panel, spacing.Related, spacing.Panel), s.Gap(5),
				s.Align(s.Center), s.NoShrink(true),
			).Children(func() {
				for _, f := range filters {
					f := f
					ui.DynamicOn(st.filter.Get, func(cur string) {
						active := cur == f.value
						bg := tk.FillQuaternary
						fg := tk.TextSecondary
						if active {
							bg = accent
							fg = s.RGB(255, 255, 255)
						}
						ui.ButtonBase().Style(
							s.Height(24), s.Padding(0, 10), s.Radius(12),
							s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
							s.Background(bg), s.TextColor(fg), s.Cursor(s.CursorPointer),
						).OnClick(func() {
							st.filter.Set(f.value)
							st.selected.Set(0)
							st.shown.Set(clipboardPageSize)
							st.showOriginal.Set(false)
							if f.value != "image" {
								st.checkedIDs = nil
							}
							c.refreshClipboardPanel()
						}).Children(func() {
							ui.Text(tr(f.key)).Style(s.FontSize(11.5), s.FontWeight(500), s.SingleLine(true))
						})
					})
				}
			})

			// Body: list + preview.
			ui.Row().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Padding(0, spacing.Panel)).Children(func() {
				// Left list (paged).
				layout.Configure(ui.ScrollView().TrackScroll(st.listScroll).Style(s.Width(340), s.Height(s.Fill), s.MinHeight(0), s.Background(cardBg), s.Radius(12), s.BorderWidth(1), s.BorderColor(cardRim)), tk).Children(func() {
					ui.DynamicOn(st.rev.Get, func(_ int) {
						_ = st.query.Get()
						curFilter := st.filter.Get()
						_ = st.shown.Get()
						entries := st.entries
						if len(entries) == 0 {
							msg := tr(i18n.ClipboardEmpty)
							if strings.TrimSpace(st.query.Peek()) != "" {
								msg = tr(i18n.ClipboardNoResults)
							}
							ui.Box().Style(s.Width(s.Fill), s.Padding(spacing.Section, spacing.Panel), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
								ui.Text(msg).Style(s.FontSize(12), s.TextColor(tk.TextTertiary), s.TextAlign(s.Center))
							})
							return
						}
						shown := st.shown.Peek()
						if shown > len(entries) || shown <= 0 {
							shown = len(entries)
						}
						ui.Column().Style(s.Width(s.Fill), s.Padding(6), s.Gap(4)).Children(func() {
							for i := 0; i < shown && i < len(entries); i++ {
								i := i
								e := entries[i]
								sel := st.selected.Peek() == i
								rowBg := cardBg
								if sel {
									rowBg = cardSelBg
								}
								ui.Row().Style(
									s.Width(s.Fill), s.Padding(6, 8), s.Gap(6),
									s.Radius(10), s.Align(s.Center),
									s.Background(rowBg), s.BorderWidth(1), s.BorderColor(cardRim),
								).Children(func() {
									// Multi-select checkbox in Screenshots tab for batch join / collage / OCR.
									if curFilter == "image" && e.Kind == clip.KindImage {
										checkIdx := slices.Index(st.checkedIDs, e.ID)
										checked := checkIdx >= 0
										badgeBg := s.Transparent
										badgeRim := s.RGBA(0, 0, 0, 0.22)
										if tk.Dark {
											badgeRim = s.RGBA(255, 255, 255, 0.28)
										}
										if checked {
											badgeBg = accent
											badgeRim = accent
										}
										chk := ui.ButtonBase().Label(fmt.Sprintf("%s #%d", zhEn("选择", "Select"), i+1)).Style(
											s.Width(20), s.Height(20), s.Radius(10),
											s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
											s.Background(badgeBg), s.BorderWidth(1.5), s.BorderColor(badgeRim),
											s.Cursor(s.CursorPointer),
											s.Hover(s.BorderColor(accent)),
											s.Pressed(s.Scale(0.92)),
										).OnClick(func() { toggleCheck(e.ID) })
										if checked {
											chk.Children(func() {
												ui.Text(fmt.Sprint(checkIdx+1)).Style(
													s.FontSize(10.5), s.FontWeight(700), s.TextColor(s.RGB(255, 255, 255)), s.SingleLine(true),
												)
											})
										}
									}

									// Clickable entry body: single click selects, double click pastes.
									ui.Row().Style(
										s.Grow(1), s.MinWidth(0), s.Gap(8), s.Align(s.Center),
										s.Cursor(s.CursorPointer),
									).OnClick(func() {
										st.selected.Set(i)
										st.showOriginal.Set(false)
										st.rev.Set(st.rev.Peek() + 1)
									}).OnPointer(func(ev ui.PointerEvent) {
										if ev.Kind == ui.PointerPress && ev.Button == 0 && ev.Clicks >= 2 {
											st.selected.Set(i)
											c.activateClipboardEntry(e, false, true)
										}
									}).Children(func() {
										c.renderHistoryRowLeading(e, tk, accent)
										ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
											ui.Text(historyEntryTitle(e, tr)).Style(s.FontSize(12.5), s.FontWeight(500), s.TextColor(tk.Text), s.SingleLine(true))
											sub := historyEntrySubtitle(e, curFilter, tr)
											ui.Text(sub).Style(s.FontSize(11), s.TextColor(tk.TextTertiary), s.SingleLine(true))
										})
									})

									// Inline quick actions (pin / delete).
									pinLabel := tr(i18n.ClipboardActionPin)
									pinFg := tk.TextTertiary
									if e.Pinned {
										pinLabel = tr(i18n.ClipboardActionUnpin)
										pinFg = pinColor
									}
									rowPinBtn := ui.ButtonBase().Label(fmt.Sprintf("%s #%d", pinLabel, i+1)).Style(
										s.Width(24), s.Height(24), s.Radius(6),
										s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
										s.TextColor(pinFg), s.Cursor(s.CursorPointer),
										s.Hover(s.Background(tk.FillTertiary), s.TextColor(pinColor)),
										s.Pressed(s.Scale(0.92)),
									).OnClick(func() {
										c.clipboardTogglePin(e.ID, !e.Pinned)
									}).Children(func() {
										ui.Icon(lucide.Star()).Style(s.FontSize(13))
									})
									overlay.Tooltip(rowPinBtn, pinLabel+" (⌘S)", overlay.TooltipProps{})

									delLabel := tr(i18n.ClipboardActionDelete)
									rowDelBtn := ui.ButtonBase().Label(fmt.Sprintf("%s #%d", delLabel, i+1)).Style(
										s.Width(24), s.Height(24), s.Radius(6),
										s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
										s.TextColor(tk.TextTertiary), s.Cursor(s.CursorPointer),
										s.Hover(s.Background(dangerFg.Alpha(0.12)), s.TextColor(dangerFg)),
										s.Pressed(s.Scale(0.92)),
									).OnClick(func() {
										c.clipboardDeleteEntry(e.ID)
									}).Children(func() {
										ui.Icon(lucide.Trash2()).Style(s.FontSize(13))
									})
									overlay.Tooltip(rowDelBtn, delLabel+" (⌘⌫)", overlay.TooltipProps{})

									if i < 9 {
										ui.Text(fmt.Sprintf("⌘%d", i+1)).Style(s.FontSize(10), s.TextColor(tk.TextTertiary), s.SingleLine(true), s.NoShrink(true))
									}
								})
							}
							if len(entries) > shown {
								ui.ButtonBase().Style(
									s.Width(s.Fill), s.Height(28), s.Radius(8),
									s.Align(s.Center), s.Justify(s.Center),
									s.Background(tk.FillQuaternary), s.TextColor(tk.TextSecondary), s.Cursor(s.CursorPointer),
								).OnClick(func() {
									st.shown.Set(st.shown.Peek() + clipboardPageSize)
									st.rev.Set(st.rev.Peek() + 1)
								}).Children(func() {
									ui.Text(zhEn("加载更多", "Load more")).Style(s.FontSize(11.5), s.SingleLine(true))
								})
							}
						})
					})
				})

				ui.Box().Style(s.Width(8))

				// Right preview + bottom action bar.
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Height(s.Fill), s.MinHeight(0), s.Radius(12), s.Overflow(s.Clip), s.Background(cardBg), s.BorderWidth(1), s.BorderColor(cardRim)).Children(func() {
					layout.Configure(ui.ScrollView().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)), tk).Children(func() {
						ui.Column().Style(s.Width(s.Fill), s.Padding(spacing.Panel), s.Gap(10)).Children(func() {
							ui.DynamicOn(st.rev.Get, func(_ int) {
								_ = st.showOriginal.Get()
								if len(st.entries) == 0 {
									ui.Text(tr(i18n.ClipboardEmpty)).Style(s.FontSize(12), s.TextColor(tk.TextTertiary))
									return
								}
								idx := st.selected.Peek()
								if idx < 0 || idx >= len(st.entries) {
									idx = 0
								}
								e := st.entries[idx]
								c.renderHistoryPreview(e, st, tk, tr, accent, pillBg, pillHover, cardRim, zhEn, smallActionBtn)
							})
						})
					})
					// Fixed action bar for the selected entry.
					ui.DynamicOn(st.rev.Get, func(_ int) {
						if len(st.entries) == 0 {
							return
						}
						idx := st.selected.Peek()
						if idx < 0 || idx >= len(st.entries) {
							idx = 0
						}
						e := st.entries[idx]
						webURLs := clip.ExtractWebURLs(e)
						ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Background(tk.Split), s.NoShrink(true))
						ui.Row().Style(
							s.Width(s.Fill), s.Height(46), s.Padding(0, spacing.Panel), s.Gap(6),
							s.Align(s.Center), s.NoShrink(true),
						).Children(func() {
							pinLabel := tr(i18n.ClipboardActionPin)
							pinAccessLabel := zhEn("收藏当前", "Pin entry")
							pinFg := tk.TextSecondary
							pinBg := pillBg
							if e.Pinned {
								pinLabel = tr(i18n.ClipboardActionUnpin)
								pinAccessLabel = zhEn("取消收藏当前", "Unpin entry")
								pinFg = pinColor
								pinBg = pinColor.Alpha(0.12)
							}
							pinBtn := ui.ButtonBase().Label(pinAccessLabel).Style(
								s.Height(28), s.Padding(0, 10), s.Radius(7),
								s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Background(pinBg), s.BorderWidth(1), s.BorderColor(cardRim),
								s.TextColor(pinFg), s.Cursor(s.CursorPointer),
								s.Hover(s.Background(pinColor.Alpha(0.18)), s.TextColor(pinColor)),
								s.Pressed(s.Scale(0.96)),
							).OnClick(func() {
								c.clipboardTogglePin(e.ID, !e.Pinned)
							}).Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
									ui.Icon(lucide.Star()).Style(s.FontSize(13), s.NoShrink(true))
									ui.Text(pinLabel).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true))
								})
							})
							overlay.Tooltip(pinBtn, pinLabel+" (⌘S)", overlay.TooltipProps{})

							delLabel := tr(i18n.ClipboardActionDelete)
							delBtn := ui.ButtonBase().Label(delLabel).Style(
								s.Width(28), s.Height(28), s.Radius(7),
								s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Background(pillBg), s.BorderWidth(1), s.BorderColor(cardRim),
								s.TextColor(tk.TextSecondary), s.Cursor(s.CursorPointer),
								s.Hover(s.Background(dangerFg.Alpha(0.12)), s.TextColor(dangerFg)),
								s.Pressed(s.Scale(0.96)),
							).OnClick(func() {
								c.clipboardDeleteEntry(e.ID)
							}).Children(func() {
								ui.Icon(lucide.Trash2()).Style(s.FontSize(13.5))
							})
							overlay.Tooltip(delBtn, delLabel+" (⌘⌫)", overlay.TooltipProps{})

							// One-click open link in default browser whenever a web URL is detected.
							if len(webURLs) > 0 {
								firstURL := webURLs[0]
								openBtn := ui.ButtonBase().Label(tr(i18n.HistoryOpenLink)).Style(
									s.Height(28), s.Padding(0, 10), s.Radius(7),
									s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
									s.Background(accent.Alpha(0.12)), s.BorderWidth(1), s.BorderColor(accent.Alpha(0.24)),
									s.TextColor(accent), s.Cursor(s.CursorPointer),
									s.Hover(s.Background(accent.Alpha(0.18))),
									s.Pressed(s.Scale(0.96)),
								).OnClick(func() {
									c.openHistoryURL(firstURL)
								}).Children(func() {
									ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
										ui.Icon(lucide.ExternalLink()).Style(s.FontSize(12.5), s.NoShrink(true))
										ui.Text(tr(i18n.HistoryOpenLink)).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true))
									})
								})
								overlay.Tooltip(openBtn, firstURL, overlay.TooltipProps{})
							}

							ui.Box().Style(s.Grow(1))

							if e.Kind == clip.KindSpeech {
								replayBtn := ui.ButtonBase().Label(tr(i18n.HistoryReplaySpeech)).Style(
									s.Height(28), s.Padding(0, 10), s.Radius(7),
									s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
									s.Background(pillBg), s.BorderWidth(1), s.BorderColor(cardRim),
									s.TextColor(tk.Text), s.Cursor(s.CursorPointer),
									s.Hover(s.Background(pillHover)),
									s.Pressed(s.Scale(0.96)),
								).OnClick(func() {
									c.speakText(e.Text, func(bridge.PlaybackState) {})
								}).Children(func() {
									ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
										ui.Icon(lucide.Volume2()).Style(s.FontSize(13), s.NoShrink(true))
										ui.Text(tr(i18n.HistoryReplaySpeech)).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true))
									})
								})
								_ = replayBtn
							}

							copyLabel := tr(i18n.ClipboardActionCopy)
							copyBtn := ui.ButtonBase().Label(copyLabel).Style(
								s.Height(28), s.Padding(0, 10), s.Radius(7),
								s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Background(pillBg), s.BorderWidth(1), s.BorderColor(cardRim),
								s.TextColor(tk.Text), s.Cursor(s.CursorPointer),
								s.Hover(s.Background(pillHover)),
								s.Pressed(s.Scale(0.96)),
							).OnClick(func() {
								c.activateClipboardEntry(e, false, false)
							}).Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
									ui.Icon(lucide.Copy()).Style(s.FontSize(13), s.NoShrink(true))
									ui.Text(copyLabel).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true))
								})
							})
							overlay.Tooltip(copyBtn, copyLabel+" (⌘C)", overlay.TooltipProps{})

							pasteLabel := tr(i18n.ClipboardActionPaste)
							pasteBtn := ui.ButtonBase().Label(pasteLabel).Style(
								s.Height(28), s.Padding(0, 12), s.Radius(7),
								s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Background(accent), s.TextColor(s.RGB(255, 255, 255)),
								s.Cursor(s.CursorPointer),
								s.Hover(s.Background(accentHover)),
								s.Pressed(s.Scale(0.96)),
							).OnClick(func() {
								c.activateClipboardEntry(e, false, true)
							}).Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
									ui.Icon(lucide.CornerDownLeft()).Style(s.FontSize(13), s.NoShrink(true))
									ui.Text(pasteLabel).Style(s.FontSize(12), s.FontWeight(600), s.SingleLine(true))
								})
							})
							overlay.Tooltip(pasteBtn, pasteLabel+" (Enter)", overlay.TooltipProps{})
						})
					})
				})
			})

			// Footer: batch image toolbar when screenshots are checked, otherwise keyboard hint.
			ui.DynamicOn(st.rev.Get, func(_ int) {
				n := len(st.checkedIDs)
				if st.filter.Get() == "image" && n > 0 {
					ui.Row().Style(
						s.Width(s.Fill), s.Height(40), s.Padding(0, spacing.Panel), s.Gap(8),
						s.Align(s.Center), s.NoShrink(true),
					).Children(func() {
						ui.Box().Style(
							s.Height(22), s.Padding(0, 8), s.Radius(6),
							s.Align(s.Center), s.Justify(s.Center),
							s.Background(accent.Alpha(0.12)), s.NoShrink(true),
						).Children(func() {
							ui.Text(fmt.Sprintf(zhEn("已选 %d 张", "%d selected"), n)).Style(
								s.FontSize(11.5), s.FontWeight(600), s.TextColor(accent), s.SingleLine(true),
							)
						})
						ui.ButtonBase().Style(
							s.Height(22), s.Padding(0, 8), s.Radius(5),
							s.Align(s.Center), s.Justify(s.Center),
							s.TextColor(tk.TextTertiary), s.Cursor(s.CursorPointer),
							s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.TextSecondary)),
						).OnClick(func() {
							st.checkedIDs = nil
							st.rev.Set(st.rev.Peek() + 1)
						}).Children(func() {
							ui.Text(zhEn("取消选择", "Clear")).Style(s.FontSize(11.5), s.SingleLine(true))
						})
						ui.Box().Style(s.Grow(1))
						smallActionBtn(lucide.ScanText(), zhEn("批量识别", "Batch OCR"), func() {
							ids := slices.Clone(st.checkedIDs)
							if len(ids) == 0 || c.clipSvc == nil || c.clipSvc.store == nil {
								return
							}
							store := c.clipSvc.store
							c.dismissClipboardPanel()
							c.scanBatch(len(ids), func(_ context.Context, i int) (*image.NRGBA, error) {
								e, ok := store.Entry(ids[i])
								if !ok || e.BlobHash == "" {
									return nil, fmt.Errorf("missing image")
								}
								img := store.Image(e.BlobHash)
								if img == nil {
									return nil, fmt.Errorf("missing image")
								}
								return img, nil
							})
						})
						if n >= 2 {
							smallActionBtn(lucide.Rows3(), tr(i18n.JoinDown), func() { joinChecked(false) })
							smallActionBtn(lucide.Columns3(), tr(i18n.JoinAcross), func() { joinChecked(true) })
							ui.ButtonBase().Style(
								s.Height(26), s.Padding(0, 10), s.Radius(7),
								s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
								s.Background(accent), s.TextColor(s.RGB(255, 255, 255)),
								s.Cursor(s.CursorPointer),
								s.Hover(s.Background(accentHover)),
								s.Pressed(s.Scale(0.96)),
							).OnClick(func() {
								ids := slices.Clone(st.checkedIDs)
								if len(ids) < 2 {
									return
								}
								c.dismissClipboardPanel()
								go func() {
									imgs := c.loadHistoryImagesByIDs(ids)
									if len(imgs) < 2 {
										return
									}
									mygo.RunOnMain(func() { c.collage(imgs) })
								}()
							}).Children(func() {
								ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
									ui.Icon(lucide.LayoutGrid()).Style(s.FontSize(12.5), s.NoShrink(true))
									ui.Text(tr(i18n.Arrange)).Style(s.FontSize(11.5), s.FontWeight(600), s.SingleLine(true))
								})
							})
						}
					})
					return
				}
				ui.Row().Style(
					s.Width(s.Fill), s.Height(32), s.Padding(0, spacing.Panel), s.Gap(8),
					s.Align(s.Center), s.NoShrink(true),
				).Children(func() {
					ui.Text(tr(i18n.ClipboardHint)).Style(s.FontSize(11), s.TextColor(tk.TextTertiary), s.SingleLine(true))
				})
			})
		})
	}
}

func (c *Coordinator) renderHistoryRowLeading(e clip.Entry, tk *theme.Tokens, accent s.Color) {
	if (e.Kind == clip.KindImage || e.Kind == clip.KindRecording) && e.BlobHash != "" && c.clipSvc != nil && c.clipSvc.store != nil {
		store := c.clipSvc.store
		if cached := store.CachedThumbnail(e.BlobHash); cached != nil {
			ui.Image(ui.NewBitmap(cached)).Fit(ui.Cover).Style(s.Width(40), s.Height(40), s.Radius(6), s.NoShrink(true))
			return
		}
		thumbSig := ui.NewSignal[*image.NRGBA](nil)
		post := ui.Current().Post
		store.LoadThumbnailAsync(e.BlobHash, func(img *image.NRGBA) {
			if img != nil && post != nil {
				post(func() { thumbSig.Set(img) })
			}
		})
		ui.DynamicOn(thumbSig.Get, func(img *image.NRGBA) {
			if img != nil {
				ui.Image(ui.NewBitmap(img)).Fit(ui.Cover).Style(s.Width(40), s.Height(40), s.Radius(6), s.NoShrink(true))
				return
			}
			icon := lucide.Image()
			if e.Kind == clip.KindRecording {
				icon = lucide.Video()
			}
			ui.Box().Style(
				s.Width(40), s.Height(40), s.Radius(6),
				s.Align(s.Center), s.Justify(s.Center),
				s.Background(tk.FillQuaternary), s.NoShrink(true),
			).Children(func() {
				ui.Icon(icon).Style(s.FontSize(15), s.TextColor(tk.TextTertiary))
			})
		})
		return
	}
	var icon *ui.SVG
	fg := tk.TextSecondary
	bg := tk.FillQuaternary
	switch e.Kind {
	case clip.KindImage:
		icon = lucide.Image()
		fg = accent
		bg = accent.Alpha(0.12)
	case clip.KindOCR:
		if e.IsQR {
			icon = lucide.QrCode()
		} else {
			icon = lucide.ScanText()
		}
		fg = s.Hex("#EA580C")
		if tk.Dark {
			fg = s.Hex("#FB923C")
		}
		bg = fg.Alpha(0.14)
	case clip.KindTranslate:
		icon = lucide.Languages()
		fg = accent
		bg = accent.Alpha(0.12)
	case clip.KindAI:
		icon = lucide.Sparkles()
		fg = s.Hex("#7C3AED")
		if tk.Dark {
			fg = s.Hex("#A78BFA")
		}
		bg = fg.Alpha(0.14)
	case clip.KindRecording:
		icon = lucide.Video()
		fg = s.Hex("#E11D48")
		if tk.Dark {
			fg = s.Hex("#FB7185")
		}
		bg = fg.Alpha(0.14)
	case clip.KindSpeech:
		icon = lucide.Volume2()
		fg = s.Hex("#0D9488")
		if tk.Dark {
			fg = s.Hex("#2DD4BF")
		}
		bg = fg.Alpha(0.14)
	default:
		icon = lucide.FileText()
	}
	ui.Box().Style(
		s.Width(30), s.Height(30), s.Radius(8),
		s.Align(s.Center), s.Justify(s.Center),
		s.Background(bg), s.NoShrink(true),
	).Children(func() {
		ui.Icon(icon).Style(s.FontSize(14.5), s.TextColor(fg))
	})
}

func (c *Coordinator) renderLazyPreviewImage(hash string, height float32, tk *theme.Tokens, draggable bool) {
	if hash == "" || c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	store := c.clipSvc.store
	initial := store.CachedPreview(hash)
	if initial == nil {
		initial = store.CachedThumbnail(hash)
	}
	imgSig := ui.NewSignal[*image.NRGBA](initial)
	if store.CachedPreview(hash) == nil {
		post := ui.Current().Post
		store.LoadPreviewAsync(hash, historyPreviewMaxEdge, func(img *image.NRGBA) {
			if img != nil && post != nil {
				post(func() { imgSig.Set(img) })
			}
		})
	}
	box := ui.Box().Style(
		s.Width(s.Fill), s.Height(height), s.Radius(8), s.Overflow(s.Clip),
		s.Background(tk.FillQuaternary), s.Align(s.Center), s.Justify(s.Center),
	)
	if draggable {
		box.DragDataFrom(func() transfer.Data {
			if full := store.Image(hash); full != nil {
				return c.dragImage(full)
			}
			return transfer.Data{}
		})
	}
	box.Children(func() {
		ui.DynamicOn(imgSig.Get, func(img *image.NRGBA) {
			if img != nil {
				ui.Image(ui.NewBitmap(img)).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
				return
			}
			ui.Icon(lucide.Image()).Style(s.FontSize(22), s.TextColor(tk.TextTertiary))
		})
	})
}

func (c *Coordinator) runWithFullHistoryImage(hash string, fn func(*image.NRGBA)) {
	if hash == "" || c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	store := c.clipSvc.store
	go func() {
		img := store.Image(hash)
		if img == nil {
			return
		}
		mygo.RunOnMain(func() { fn(img) })
	}()
}

func (c *Coordinator) renderHistoryPreview(
	e clip.Entry,
	st *clipboardPanelState,
	tk *theme.Tokens,
	tr func(i18n.Key) string,
	accent, pillBg, pillHover, cardRim s.Color,
	zhEn func(string, string) string,
	smallActionBtn func(*ui.SVG, string, func()),
) {
	switch e.Kind {
	case clip.KindImage:
		if e.BlobHash != "" && c.clipSvc != nil && c.clipSvc.store != nil {
			c.renderLazyPreviewImage(e.BlobHash, 240, tk, true)
			hash := e.BlobHash
			ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
				smallActionBtn(lucide.Pin(), tr(i18n.ActionPin), func() {
					c.dismissClipboardPanel()
					c.runWithFullHistoryImage(hash, func(img *image.NRGBA) { c.pinCentered(img) })
				})
				smallActionBtn(lucide.Pencil(), tr(i18n.EditImage), func() {
					c.dismissClipboardPanel()
					c.runWithFullHistoryImage(hash, c.editImage)
				})
				smallActionBtn(lucide.Download(), tr(i18n.ActionSave), func() {
					c.dismissClipboardPanel()
					c.runWithFullHistoryImage(hash, func(img *image.NRGBA) {
						c.handleSelection(capture.Selection{Image: img}, actionSave)
					})
				})
				smallActionBtn(lucide.ScanText(), tr(i18n.ActionOCR), func() {
					c.dismissClipboardPanel()
					c.runWithFullHistoryImage(hash, c.RecognizeSelection)
				})
			})
		}

	case clip.KindOCR:
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			badge := tr(i18n.HistoryTabOCR)
			if e.IsQR {
				badge = tr(i18n.ActionQR)
			}
			historyMetaPill(badge, accent, tk)
			if e.Engine != "" {
				historyMetaPill(e.Engine, tk.TextSecondary, tk)
			}
			ui.Box().Style(s.Grow(1))
			if e.BlobHash != "" {
				label := tr(i18n.HistoryViewOriginal)
				if st.showOriginal.Peek() {
					label = tr(i18n.OCRHideOriginal)
				}
				smallActionBtn(lucide.Image(), label, func() {
					st.showOriginal.Set(!st.showOriginal.Peek())
					st.rev.Set(st.rev.Peek() + 1)
				})
			}
			if strings.TrimSpace(e.Text) != "" {
				smallActionBtn(lucide.Languages(), tr(i18n.PanelTitleTranslate), func() {
					c.dismissClipboardPanel()
					c.TranslateText(e.Text, "")
				})
			}
		})
		if st.showOriginal.Peek() && e.BlobHash != "" {
			c.renderLazyPreviewImage(e.BlobHash, 180, tk, false)
		}
		if len(e.Barcodes) > 0 {
			ui.Column().Style(
				s.Width(s.Fill), s.Padding(8, 10), s.Gap(6),
				s.Radius(8), s.Background(tk.FillQuaternary),
			).Children(func() {
				for _, code := range e.Barcodes {
					code := code
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Text(code).Selectable().Style(s.Grow(1), s.FontSize(12.5), s.TextColor(tk.Text))
						if bridge.IsAllowedWebURL(code) {
							smallActionBtn(lucide.ExternalLink(), tr(i18n.HistoryOpenLink), func() { c.openHistoryURL(code) })
						}
					})
				}
			})
		}
		if e.Text != "" && (!e.IsQR || len(e.Barcodes) == 0) {
			ui.Text(e.Text).Selectable().Style(s.FontSize(13), s.LineHeight(1.6), s.TextColor(tk.Text))
		}

	case clip.KindTranslate:
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			if e.SourceLang != "" || e.TargetLang != "" {
				historyMetaPill(formatLangPair(e.SourceLang, e.TargetLang, tr), accent, tk)
			}
			if e.Engine != "" {
				historyMetaPill(e.Engine, tk.TextSecondary, tk)
			}
			ui.Box().Style(s.Grow(1))
			smallActionBtn(lucide.Languages(), zhEn("打开翻译", "Open"), func() {
				c.dismissClipboardPanel()
				c.TranslateText(e.SourceText, e.TargetLang)
			})
		})
		ui.Column().Style(
			s.Width(s.Fill), s.Padding(10), s.Gap(4),
			s.Radius(8), s.Background(tk.FillQuaternary),
		).Children(func() {
			ui.Text(tr(i18n.PanelOriginal)).Style(s.FontSize(11), s.FontWeight(600), s.TextColor(tk.TextTertiary))
			ui.Text(e.SourceText).Selectable().Style(s.FontSize(12.5), s.LineHeight(1.55), s.TextColor(tk.TextSecondary))
		})
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Text(tr(i18n.PanelTranslation)).Style(s.FontSize(11), s.FontWeight(600), s.TextColor(accent))
			ui.Text(e.Text).Selectable().Style(s.FontSize(13), s.LineHeight(1.6), s.TextColor(tk.Text))
		})

	case clip.KindAI:
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			title := e.Title
			if title == "" {
				title = tr(i18n.HistoryTabAI)
			}
			historyMetaPill(title, accent, tk)
			if e.Engine != "" {
				historyMetaPill(e.Engine, tk.TextSecondary, tk)
			}
		})
		if e.BlobHash != "" {
			c.renderLazyPreviewImage(e.BlobHash, 120, tk, false)
		} else if e.SourceText != "" {
			ui.Column().Style(
				s.Width(s.Fill), s.Padding(8, 10), s.Gap(2),
				s.Radius(8), s.Background(tk.FillQuaternary),
			).Children(func() {
				ui.Text(e.SourceText).Selectable().Style(s.FontSize(12), s.LineHeight(1.5), s.TextColor(tk.TextSecondary))
			})
		}
		mdSig := ui.NewSignal(e.Text)
		markdown.Markdown(mdSig, markdown.MarkdownProps{
			Variant:               markdown.Chat,
			FontSize:              13,
			LineHeight:            1.55,
			FullFeaturedCodeBlock: true,
			OnLink:                c.openHistoryURL,
		})

	case clip.KindRecording:
		if e.BlobHash != "" {
			c.renderLazyPreviewImage(e.BlobHash, 200, tk, false)
		}
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			if e.Format != "" {
				historyMetaPill(e.Format, accent, tk)
			}
			if e.DurationSec > 0 {
				historyMetaPill(fmt.Sprintf("%.1fs", e.DurationSec), tk.TextSecondary, tk)
			}
			if e.Width > 0 && e.Height > 0 {
				historyMetaPill(fmt.Sprintf("%d × %d", e.Width, e.Height), tk.TextSecondary, tk)
			}
			if e.FileSize > 0 {
				historyMetaPill(formatFileSize(e.FileSize), tk.TextSecondary, tk)
			}
		})
		// Check recording file availability asynchronously so network/external volumes never stall the UI.
		existsSig := ui.NewSignal(0) // 0=checking, 1=exists, -1=missing
		filePath := e.FilePath
		post := ui.Current().Post
		go func() {
			status := -1
			if filePath != "" {
				if _, err := os.Stat(filePath); err == nil {
					status = 1
				}
			}
			if post != nil {
				post(func() { existsSig.Set(status) })
			}
		}()
		ui.DynamicOn(existsSig.Get, func(status int) {
			if status == -1 {
				ui.Text(tr(i18n.HistoryFileMissing)).Style(s.FontSize(12), s.TextColor(tk.TextTertiary))
				return
			}
			if status == 0 {
				return
			}
			ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true)).Children(func() {
					smallActionBtn(lucide.Play(), tr(i18n.HistoryOpenFile), func() {
						go func() { _ = bridge.OpenFile(filePath) }()
					})
					smallActionBtn(lucide.FolderOpen(), tr(i18n.ShowInFinder), func() {
						go func() { _ = bridge.RevealInFinder(c.ctx, filePath) }()
					})
				})
				ui.Text(filePath).Selectable().Style(s.FontSize(11), s.TextColor(tk.TextTertiary))
			})
		})

	case clip.KindSpeech:
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			if e.Engine != "" {
				historyMetaPill(e.Engine, accent, tk)
			}
			if e.Voice != "" {
				historyMetaPill(e.Voice, tk.TextSecondary, tk)
			}
			if e.TargetLang != "" {
				historyMetaPill(e.TargetLang, tk.TextSecondary, tk)
			}
		})
		ui.Text(e.Text).Selectable().Style(s.FontSize(13), s.LineHeight(1.6), s.TextColor(tk.Text))

	case clip.KindFile:
		for _, name := range e.FileNames {
			ui.Text(name).Style(s.FontSize(12.5), s.TextColor(tk.Text), s.SingleLine(true))
		}
		for _, u := range e.URLs {
			ui.Text(u).Style(s.FontSize(11), s.TextColor(tk.TextTertiary))
		}

	default:
		ui.Text(e.Text).Selectable().Style(s.FontSize(13), s.LineHeight(1.6), s.TextColor(tk.Text))
	}

	// Detected web links quick-launch chips (for multi-link text/OCR/translation entries).
	if urls := clip.ExtractWebURLs(e); len(urls) > 1 {
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			for _, u := range urls {
				u := u
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Icon(lucide.Link2()).Style(s.FontSize(12), s.TextColor(accent), s.NoShrink(true))
					ui.Text(u).Style(s.Grow(1), s.MinWidth(0), s.FontSize(11.5), s.TextColor(accent), s.SingleLine(true))
					smallActionBtn(lucide.ExternalLink(), tr(i18n.HistoryOpenLink), func() { c.openHistoryURL(u) })
				})
			}
		})
	}

	meta := historyPreviewMeta(e, tr)
	ui.Text(meta).Style(s.FontSize(11), s.TextColor(tk.TextTertiary), s.SingleLine(true))
}

func historyMetaPill(label string, fg s.Color, tk *theme.Tokens) {
	ui.Box().Style(
		s.Height(20), s.Padding(0, 7), s.Radius(5),
		s.Align(s.Center), s.Justify(s.Center),
		s.Background(tk.FillQuaternary), s.NoShrink(true),
	).Children(func() {
		ui.Text(label).Style(s.FontSize(10.5), s.FontWeight(500), s.TextColor(fg), s.SingleLine(true))
	})
}

func historyKindLabel(kind clip.Kind, isQR bool, tr func(i18n.Key) string) string {
	switch kind {
	case clip.KindImage:
		return tr(i18n.HistoryTabScreenshot)
	case clip.KindOCR:
		if isQR {
			return tr(i18n.ActionQR)
		}
		return tr(i18n.HistoryTabOCR)
	case clip.KindTranslate:
		return tr(i18n.HistoryTabTranslate)
	case clip.KindAI:
		return tr(i18n.HistoryTabAI)
	case clip.KindRecording:
		return tr(i18n.HistoryTabRecording)
	case clip.KindSpeech:
		return tr(i18n.HistoryTabSpeech)
	case clip.KindFile:
		return tr(i18n.ClipboardFile)
	default:
		return tr(i18n.ClipboardText)
	}
}

func historyEntryTitle(e clip.Entry, tr func(i18n.Key) string) string {
	switch e.Kind {
	case clip.KindImage:
		if e.Width > 0 && e.Height > 0 {
			return fmt.Sprintf("%s · %d × %d", tr(i18n.HistoryTabScreenshot), e.Width, e.Height)
		}
		return tr(i18n.HistoryTabScreenshot)
	case clip.KindRecording:
		if e.Title != "" {
			return e.Title
		}
		if e.Format != "" {
			return tr(i18n.HistoryTabRecording) + " · " + e.Format
		}
		return tr(i18n.HistoryTabRecording)
	case clip.KindAI:
		prefix := e.Title
		if prefix == "" {
			prefix = tr(i18n.HistoryTabAI)
		}
		snippet := firstLineSnippet(e.Text, 28)
		if snippet != "" {
			return prefix + " · " + snippet
		}
		return prefix
	case clip.KindTranslate:
		if s := firstLineSnippet(e.Text, 40); s != "" {
			return s
		}
		return firstLineSnippet(e.SourceText, 40)
	case clip.KindOCR:
		if e.IsQR && len(e.Barcodes) > 0 {
			return firstLineSnippet(e.Barcodes[0], 40)
		}
		if s := firstLineSnippet(e.Text, 40); s != "" {
			return s
		}
		return tr(i18n.HistoryTabOCR)
	case clip.KindFile:
		if len(e.FileNames) > 0 {
			if len(e.FileNames) == 1 {
				return e.FileNames[0]
			}
			return fmt.Sprintf("%s +%d", e.FileNames[0], len(e.FileNames)-1)
		}
		return tr(i18n.ClipboardFile)
	default:
		if s := firstLineSnippet(e.Text, 42); s != "" {
			return s
		}
		return tr(i18n.ClipboardText)
	}
}

func clipboardEntryTitle(e clip.Entry) string {
	switch e.Kind {
	case clip.KindFile:
		if len(e.FileNames) > 0 {
			if len(e.FileNames) == 1 {
				return e.FileNames[0]
			}
			return fmt.Sprintf("%s +%d", e.FileNames[0], len(e.FileNames)-1)
		}
		return "file"
	case clip.KindImage:
		return "Image"
	default:
		if s := firstLineSnippet(e.Text, 42); s != "" {
			return s
		}
		return "Text"
	}
}

func firstLineSnippet(text string, limit int) string {
	text = strings.TrimSpace(text)
	text = strings.ReplaceAll(text, "\n", " ")
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

func historyEntrySubtitle(e clip.Entry, curFilter string, tr func(i18n.Key) string) string {
	var parts []string
	if e.Pinned {
		parts = append(parts, "★")
	}
	if curFilter == "all" || curFilter == "pinned" {
		parts = append(parts, historyKindLabel(e.Kind, e.IsQR, tr))
	}
	switch e.Kind {
	case clip.KindRecording:
		if e.Format != "" {
			parts = append(parts, e.Format)
		}
		if e.DurationSec > 0 {
			parts = append(parts, fmt.Sprintf("%.1fs", e.DurationSec))
		}
	case clip.KindTranslate:
		if e.Engine != "" {
			parts = append(parts, e.Engine)
		}
	case clip.KindAI, clip.KindOCR, clip.KindSpeech:
		if e.Engine != "" {
			parts = append(parts, e.Engine)
		}
	default:
		src := e.SourceName
		if src == "" {
			src = e.SourceApp
		}
		if src != "" {
			parts = append(parts, src)
		}
	}
	if len(parts) == 0 {
		return e.LastUsedAt.Format("15:04")
	}
	return strings.Join(parts, " · ")
}

func historyPreviewMeta(e clip.Entry, tr func(i18n.Key) string) string {
	var parts []string
	parts = append(parts, historyKindLabel(e.Kind, e.IsQR, tr))
	if e.Width > 0 && e.Height > 0 && e.Kind == clip.KindImage {
		parts = append(parts, fmt.Sprintf("%d × %d px", e.Width, e.Height))
	}
	if src := e.SourceName; src != "" {
		parts = append(parts, src)
	} else if e.SourceApp != "" {
		parts = append(parts, e.SourceApp)
	}
	parts = append(parts, e.LastUsedAt.Format("2006-01-02 15:04"))
	return strings.Join(parts, " · ")
}

func formatLangPair(src, dst string, tr func(i18n.Key) string) string {
	name := func(code string) string {
		if code == "" || code == "auto" {
			return tr(i18n.SettingsTargetAuto)
		}
		return manualTargetLabel(code, tr)
	}
	return name(src) + " → " + name(dst)
}

func formatFileSize(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
	)
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (c *Coordinator) clipboardTogglePin(id string, pinned bool) {
	if id == "" || c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	c.clipSvc.store.SetPinned(id, pinned)
	c.refreshClipboardPanel()
}

func (c *Coordinator) clipboardDeleteEntry(id string) {
	if id == "" || c.clipSvc == nil || c.clipSvc.store == nil {
		return
	}
	c.clipSvc.store.Delete(id)
	c.refreshClipboardPanel()
}

func (c *Coordinator) clipboardDeleteSelected() {
	st := c.clipState
	if st == nil || len(st.entries) == 0 {
		return
	}
	idx := st.selected.Peek()
	if idx < 0 || idx >= len(st.entries) {
		return
	}
	c.clipboardDeleteEntry(st.entries[idx].ID)
}

func (c *Coordinator) clipboardDirectPick(i int) {
	st := c.clipState
	if st == nil || i < 0 || i >= len(st.entries) {
		return
	}
	st.selected.Set(i)
	c.clipboardActivate(false, true)
}
