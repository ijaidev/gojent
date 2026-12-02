package tui

import "github.com/charmbracelet/lipgloss"

type theme struct {
	app        lipgloss.Style
	header     lipgloss.Style
	subtitle   lipgloss.Style
	panel      lipgloss.Style
	section    lipgloss.Style
	selected   lipgloss.Style
	normal     lipgloss.Style
	muted      lipgloss.Style
	accent     lipgloss.Style
	badgeOK    lipgloss.Style
	badgeWarn  lipgloss.Style
	badgeMuted lipgloss.Style
	badgeStar  lipgloss.Style
	errBanner  lipgloss.Style
	okBanner   lipgloss.Style
	infoBanner lipgloss.Style
	help       lipgloss.Style
	label      lipgloss.Style
	labelFocus lipgloss.Style
	danger     lipgloss.Style
}

func defaultTheme() theme {
	accentColor := lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#60A5FA"}
	mutedColor := lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	borderColor := lipgloss.AdaptiveColor{Light: "#D1D5DB", Dark: "#374151"}
	okColor := lipgloss.AdaptiveColor{Light: "#059669", Dark: "#34D399"}
	warnColor := lipgloss.AdaptiveColor{Light: "#D97706", Dark: "#FBBF24"}
	errColor := lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}
	selectedBg := lipgloss.AdaptiveColor{Light: "#EFF6FF", Dark: "#1E293B"}

	return theme{
		app: lipgloss.NewStyle().Padding(1, 2),
		header: lipgloss.NewStyle().
			Bold(true).
			Foreground(accentColor),
		subtitle: lipgloss.NewStyle().
			Foreground(mutedColor),
		panel: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(borderColor).
			Padding(1, 2),
		section: lipgloss.NewStyle().
			Bold(true).
			Foreground(accentColor).
			MarginBottom(1),
		selected: lipgloss.NewStyle().
			Bold(true).
			Background(selectedBg).
			Foreground(accentColor).
			Padding(0, 1),
		normal: lipgloss.NewStyle().
			Padding(0, 1),
		muted: lipgloss.NewStyle().
			Foreground(mutedColor),
		accent: lipgloss.NewStyle().
			Bold(true).
			Foreground(accentColor),
		badgeOK: lipgloss.NewStyle().
			Bold(true).
			Foreground(okColor),
		badgeWarn: lipgloss.NewStyle().
			Bold(true).
			Foreground(warnColor),
		badgeMuted: lipgloss.NewStyle().
			Foreground(mutedColor),
		badgeStar: lipgloss.NewStyle().
			Bold(true).
			Foreground(warnColor),
		errBanner: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(errColor).
			Foreground(errColor).
			PaddingLeft(1),
		okBanner: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(okColor).
			Foreground(okColor).
			PaddingLeft(1),
		infoBanner: lipgloss.NewStyle().
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(accentColor).
			Foreground(accentColor).
			PaddingLeft(1),
		help: lipgloss.NewStyle().
			Foreground(mutedColor).
			MarginTop(1),
		label: lipgloss.NewStyle().
			Width(14).
			Foreground(mutedColor),
		labelFocus: lipgloss.NewStyle().
			Width(14).
			Bold(true).
			Foreground(accentColor),
		danger: lipgloss.NewStyle().
			Bold(true).
			Foreground(errColor),
	}
}
