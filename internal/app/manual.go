package app

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
	"github.com/xkrfer/kairo/internal/bridge"
	"github.com/xkrfer/kairo/internal/i18n"
	"github.com/xkrfer/kairo/internal/layout"
	"github.com/xkrfer/kairo/internal/spacing"
)

type manualLangOption struct {
	value string
	key   i18n.Key
}

var manualLanguageOptions = []manualLangOption{
	{TranslateTargetAuto, i18n.SettingsTargetAuto},
	{LanguageZhCN, i18n.SettingsTargetZhCN},
	{LanguageZhTW, i18n.SettingsTargetZhTW},
	{LanguageEN, i18n.SettingsTargetEnglish},
	{LanguageJA, i18n.SettingsTargetJA},
	{LanguageKO, i18n.SettingsTargetKO},
	{LanguageFR, i18n.SettingsTargetFR},
	{LanguageDE, i18n.SettingsTargetDE},
	{LanguageES, i18n.SettingsTargetES},
	{LanguageRU, i18n.SettingsTargetRU},
	{LanguagePT, i18n.SettingsTargetPT},
	{LanguageIT, i18n.SettingsTargetIT},
}

func (c *Coordinator) ManualTranslation() { c.inputTranslation("") }

func (c *Coordinator) inputTranslation(initial string) {
	c.selectionGen.Add(1)
	if c.inputWindow != nil {
		c.inputWindow.Focus()
		return
	}
	c.panel.Hide()
	c.cfgMu.Lock()
	c.translationSession = nil
	c.translationSelection, c.translationSource = 0, ""
	target := normalizeTranslateTarget(c.cfg.TranslateTarget)
	c.cfgMu.Unlock()
	tr := c.bundle.TNow
	var w *mygo.Window
	dismiss := func() {
		if w == nil {
			return
		}
		win := w
		if c.inputWindow == win {
			c.inputWindow = nil
		}
		// Order out immediately so teardown never paints a distorted last frame.
		win.Hide()
		mygo.RunOnMain(func() {
			win.Destroy()
		})
	}
	submit := func(v, chosenTarget string) {
		dismiss()
		chosenTarget = normalizeTranslateTarget(chosenTarget)
		c.cfgMu.Lock()
		changed := chosenTarget != "" && chosenTarget != c.cfg.TranslateTarget
		if changed {
			c.cfg.TranslateTarget = chosenTarget
		}
		cfg := c.cfg
		persist := c.persistConfig
		c.cfgMu.Unlock()
		if changed && persist != nil {
			go func() { _ = persist(cfg) }()
		}
		// Open the translation panel on the next main-loop turn after this panel
		// has ordered out so window transitions stay crisp without scale artifacts.
		mygo.RunOnMain(func() {
			c.TranslateText(v, chosenTarget)
		})
	}
	const defaultW, defaultH = 540, 320
	pos := centeredPosition(defaultW, defaultH)
	content := manualViewWithOptions(initial, target, tr, dismiss, submit)
	w = mygo.NewWindow(mygo.WindowOptions{
		Title:           tr(i18n.ManualTranslation),
		Width:           defaultW,
		Height:          defaultH,
		MinWidth:        420,
		MinHeight:       240,
		MaxWidth:        880,
		MaxHeight:       620,
		Frameless:       true,
		Transparent:     true,
		Vibrancy:        mygo.VibrancyPopover,
		Panel:           true,
		CornerRadius:    16,
		Hidden:          true,
		Position:        pos,
		BackgroundColor: "#00000000",
		Content:         ui.View(content),
	})
	bridge.ConfigureResultWindow(w.NativeHandle(), false)
	c.inputWindow = w
	w.OnClosed(func() {
		if c.inputWindow == w {
			c.inputWindow = nil
		}
	})
	w.Show()
	w.Focus()
}

func manualTargetLabel(target string, tr func(i18n.Key) string) string {
	switch target {
	case LanguageZhCN:
		return tr(i18n.SettingsTargetZhCN)
	case LanguageZhTW:
		return tr(i18n.SettingsTargetZhTW)
	case LanguageEN:
		return tr(i18n.SettingsTargetEnglish)
	case LanguageJA:
		return tr(i18n.SettingsTargetJA)
	case LanguageKO:
		return tr(i18n.SettingsTargetKO)
	case LanguageFR:
		return tr(i18n.SettingsTargetFR)
	case LanguageDE:
		return tr(i18n.SettingsTargetDE)
	case LanguageES:
		return tr(i18n.SettingsTargetES)
	case LanguageRU:
		return tr(i18n.SettingsTargetRU)
	case LanguagePT:
		return tr(i18n.SettingsTargetPT)
	case LanguageIT:
		return tr(i18n.SettingsTargetIT)
	default:
		return tr(i18n.SettingsTargetAuto)
	}
}

func manualView(initial string, tr func(i18n.Key) string, cancel func(), translate func(string)) func() {
	return manualViewWithOptions(initial, TranslateTargetAuto, tr, cancel, func(v, _ string) {
		translate(v)
	})
}

func manualViewWithTarget(initial, targetLabel string, tr func(i18n.Key) string, cancel func(), translate func(string)) func() {
	return manualViewWithOptions(initial, targetLabel, tr, cancel, func(v, _ string) {
		translate(v)
	})
}

func manualViewWithOptions(initial, initialTarget string, tr func(i18n.Key) string, cancel func(), translate func(string, string)) func() {
	return func() {
		theme.Apply()
		tk := theme.TokensOf()
		text := ui.NewSignal(initial)
		target := ui.NewSignal(normalizeTranslateTarget(initialTarget))
		langMenuOpen := ui.NewSignal(false)
		submit := func() {
			if v := strings.TrimSpace(text.Peek()); v != "" {
				translate(v, target.Peek())
			}
		}
		ui.Shortcut(0, ui.KeyEscape, cancel)
		ui.Shortcut(ui.Cmd, ui.KeyEnter, submit)

		isChinese := tr(i18n.ManualTranslation) == "输入翻译"
		zhEn := func(zh, en string) string {
			if isChinese {
				return zh
			}
			return en
		}

		// Match ResultPanel's Apple Design material tokens exactly.
		accent := s.Hex("#2B7CFF")
		accentHover := s.Hex("#1A66E8")
		glassRim := s.RGBA(255, 255, 255, 0.52)
		cardBg := s.RGBA(255, 255, 255, 0.92)
		cardRim := s.RGBA(15, 23, 42, 0.08)
		cardShadow := s.Shadow(
			s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(15, 23, 42, 0.07)},
			s.BoxShadow{Y: 1, Blur: 3, Color: s.RGBA(15, 23, 42, 0.04)},
		)
		if tk.Dark {
			accent = s.Hex("#3B8BFF")
			accentHover = s.Hex("#5EA2FF")
			glassRim = s.RGBA(255, 255, 255, 0.14)
			cardBg = s.RGBA(30, 34, 43, 0.90)
			cardRim = s.RGBA(255, 255, 255, 0.10)
			cardShadow = s.Shadow(s.BoxShadow{Y: 4, Blur: 14, Color: s.RGBA(0, 0, 0, 0.34)})
		}

		ui.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill),
			s.Padding(0, spacing.Panel, spacing.Group, spacing.Panel),
			s.Gap(spacing.Related),
			s.Background(s.Transparent),
			s.Radius(16),
			s.BorderWidth(1), s.BorderColor(glassRim),
		).Children(func() {
			// Compact draggable header bar matching ResultPanel.
			ui.Row().DragWindow().Style(
				s.Width(s.Fill), s.Padding(10, 0, 0, 0), s.Gap(8),
				s.Align(s.Center), s.NoShrink(true),
			).Children(func() {
				ui.Box().Style(
					s.Width(22), s.Height(22), s.Radius(6),
					s.Align(s.Center), s.Justify(s.Center),
					s.Background(accent.Alpha(0.12)), s.NoShrink(true),
				).Children(func() {
					ui.Icon(lucide.Languages()).Style(s.FontSize(13), s.TextColor(accent))
				})
				ui.Text(tr(i18n.ManualTranslation)).Style(
					s.FontSize(13.5), s.FontWeight(600), s.LetterSpacing(-0.01),
					s.TextColor(tk.Text), s.Grow(1), s.SingleLine(true),
				)

				// Interactive target language picker matching ResultPanel.
				langTrigger := ui.ButtonBase().Style(
					s.Height(24), s.Padding(0, 8), s.Radius(6),
					s.Align(s.Center), s.Gap(4), s.NoShrink(true),
					s.Background(tk.FillQuaternary), s.Cursor(s.CursorPointer),
					s.Hover(s.Background(tk.FillTertiary)),
					s.Pressed(s.Scale(0.97)),
				).OnClick(func() {
					langMenuOpen.Set(!langMenuOpen.Peek())
				}).Children(func() {
					ui.Text(func() string {
						return "→ " + manualTargetLabel(target.Get(), tr)
					}).Style(s.FontSize(11.5), s.FontWeight(500), s.TextColor(tk.TextSecondary), s.SingleLine(true))
					ui.Icon(lucide.ChevronDown()).Style(s.FontSize(10.5), s.TextColor(tk.TextTertiary), s.NoShrink(true))
				})
				overlay.Popover(langTrigger, langMenuOpen, overlay.PopoverProps{
					Placement: overlay.Bottom,
					Style:     s.Padding(0),
				}, func() {
					layout.Configure(ui.ScrollView().Style(s.Width(164), s.MaxHeight(240)), tk).Children(func() {
						ui.Column().Style(s.Width(s.Fill), s.Padding(4), s.Gap(2)).Children(func() {
							ui.Dynamic(func() {
								cur := target.Get()
								for _, opt := range manualLanguageOptions {
									opt := opt
									selected := cur == opt.value
									rowBg := tk.BgElevated
									if selected {
										rowBg = tk.FillQuaternary
									}
									ui.ButtonBase().Style(
										s.Width(s.Fill), s.Height(28), s.Padding(0, 8), s.Radius(6),
										s.Background(rowBg), s.Align(s.Center), s.Gap(4),
										s.Cursor(s.CursorPointer), s.Hover(s.Background(tk.FillQuaternary)),
									).OnClick(func() {
										target.Set(opt.value)
										langMenuOpen.Set(false)
									}).Children(func() {
										ui.Text(tr(opt.key)).Style(s.FontSize(12), s.TextColor(tk.Text), s.Grow(1), s.SingleLine(true))
										if selected {
											ui.Icon(lucide.Check()).Style(s.FontSize(12), s.TextColor(accent), s.NoShrink(true))
										}
									})
								}
							})
						})
					})
				})

				action.ActionIcon(lucide.X(), action.ActionIconProps{
					Size:  theme.Small,
					Title: tr(i18n.PanelClose),
				}).OnClick(cancel)
			})

			// Grounded ResultPanel-style text card.
			ui.Column().Style(
				s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
				s.Padding(spacing.Group, spacing.Panel, spacing.Related, spacing.Panel),
				s.Gap(spacing.Related),
				s.Radius(12), s.Background(cardBg),
				s.BorderWidth(1), s.BorderColor(cardRim),
				cardShadow,
			).Children(func() {
				ta := ui.TextArea(text).Placeholder(zhEn("输入或粘贴需要翻译的文本…", "Type or paste text to translate…")).AutoFocus()
				layout.Configure(ta, tk).Style(
					s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
					s.FontSize(13.5), s.LineHeight(1.6),
					s.TextColor(tk.Text), s.Background(s.Transparent),
					s.BorderWidth(0), s.Padding(0),
				)

				ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Background(tk.Split), s.NoShrink(true))

				// Grounded footer inside card matching ResultPanel proportions.
				ui.Row().Style(
					s.Width(s.Fill), s.Height(28), s.Align(s.Center), s.Gap(8), s.NoShrink(true),
				).Children(func() {
					ui.Text(func() string {
						v := strings.TrimSpace(text.Get())
						if v == "" {
							return zhEn("Enter 换行 · ⌘↩ 翻译", "Enter newline · ⌘↩ translate")
						}
						n := utf8.RuneCountInString(v)
						if isChinese {
							return fmt.Sprintf("%d 字 · ⌘↩ 翻译", n)
						}
						if n == 1 {
							return "1 char · ⌘↩ translate"
						}
						return fmt.Sprintf("%d chars · ⌘↩ translate", n)
					}).Style(s.FontSize(11.5), s.TextColor(tk.TextTertiary), s.SingleLine(true))

					ui.Show(func() bool { return text.Get() != "" }, func() {
						ui.ButtonBase().Style(
							s.Height(22), s.Padding(0, 6), s.Radius(5),
							s.Align(s.Center), s.Justify(s.Center),
							s.TextColor(tk.TextTertiary), s.Cursor(s.CursorPointer),
							s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.TextSecondary)),
						).OnClick(func() { text.Set("") }).Children(func() {
							ui.Row().Style(s.Align(s.Center), s.Gap(3)).Children(func() {
								ui.Icon(lucide.X()).Style(s.FontSize(11))
								ui.Text(zhEn("清空", "Clear")).Style(s.FontSize(11), s.FontWeight(500), s.SingleLine(true))
							})
						})
					})

					ui.Box().Style(s.Grow(1))

					ui.ButtonBase().Label(tr(i18n.ActionCancel)).Style(
						s.Height(26), s.Padding(0, 10), s.Radius(6.5),
						s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
						s.Background(s.Transparent), s.TextColor(tk.TextSecondary),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
						s.Pressed(s.Scale(0.97)),
					).OnClick(cancel).Children(func() {
						ui.Text(tr(i18n.ActionCancel)).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true))
					})

					ui.ButtonBase().Label(tr(i18n.PanelTitleTranslate)).Disabled(func() bool {
						return strings.TrimSpace(text.Get()) == ""
					}).Style(
						s.Height(26), s.Padding(0, 12), s.Radius(6.5),
						s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
						s.Background(accent), s.TextColor(s.RGB(255, 255, 255)),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(accentHover)),
						s.Pressed(s.Scale(0.97)),
						s.Disabled(s.Background(accent.Alpha(0.38)), s.TextColor(s.RGBA(255, 255, 255, 0.72)), s.Cursor(s.CursorDefault)),
					).OnClick(submit).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
							ui.Icon(lucide.Languages()).Style(s.FontSize(12.5), s.NoShrink(true))
							ui.Text(tr(i18n.PanelTitleTranslate)).Style(s.FontSize(12), s.FontWeight(600), s.SingleLine(true))
						})
					})
				})
			})
		})
	}
}
