package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// welcomeWordmark is the 3-line ASCII wordmark shown on the idle/welcome
// screen. Box-drawing glyphs render cleanly across every monospace font
// (no fallback boxes), and the silhouette stays light enough not to fight
// the chat content visually.
var welcomeWordmark = [3]string{
	"  ┌─┐ ┌─┐ ┬┌─ ┬ ┌┐┌",
	"  │ ┬ │ │ ├┴┐ │ │││",
	"  └─┘ └─┘ ┴ ┴ ┴ ┘└┘",
}

// renderWelcomeViewport takes the exact space left by the live composer,
// including wrapped drafts, menus and notifications. Keep a little more
// whitespace below the panel than above it so the input stays distinct.
func (m Model) renderWelcomeViewport(rows int) string {
	if rows < 1 {
		return ""
	}
	body := m.welcomeContent(rows)
	slack := max(rows-lipgloss.Height(body), 0)
	// Leave room for the first-run safety note even as it disappears.
	top := slack * 2 / 5
	if m.width >= 60 && rows >= 14 {
		top = min(top, (rows-14)*2/5)
	}
	return strings.Repeat("\n", top) + body + strings.Repeat("\n", slack-top)
}

// renderWelcomePanel is the stand-alone layout with a single-line composer.
func (m Model) renderWelcomePanel() string {
	return m.welcomeContent(welcomeLineBudget(m.height))
}

func (m Model) welcomeContent(lineBudget int) string {
	logoStyle := lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true)
	versionStyle := lipgloss.NewStyle().Foreground(ColorMuted)
	tipStyle := lipgloss.NewStyle().Foreground(ColorMuted)
	pathStyle := lipgloss.NewStyle().Foreground(ColorText).Bold(true)
	kbdStyle := lipgloss.NewStyle().Foreground(ColorHighlight).Bold(true)
	width := m.width
	if width <= 0 {
		width = 80
	}

	version := safeKeyEntryText(m.version)
	if version != "" && !strings.HasPrefix(version, "v") && !strings.HasPrefix(version, "V") {
		version = "v" + version
	}

	// While choosing a command or looking through history, leave the menu
	// in focus. Never clip a wordmark or duplicate the menu's key guide.
	if !m.firstLaunchWelcomePending && m.input.hasComposerGuidance() {
		if mode := m.welcomeCompactModeHint(); mode != "" {
			return ansi.Truncate(mode, width, "…")
		}
		return ""
	}

	// On tiny terminals the mode and two discovery keys take priority.
	if width < 28 || lineBudget < 7 {
		title := logoStyle.Render("Gokin")
		if version != "" && width >= 14 {
			title += versionStyle.Render(" " + version)
		}
		mode := m.welcomeCompactModeHint()
		compactKeys := kbdStyle.Render(m.keyLabel("Ctrl+P")) + tipStyle.Render(" · ") + kbdStyle.Render("?")
		actions := kbdStyle.Render(m.keyLabel("Ctrl+P")) + tipStyle.Render(" actions")
		shortcuts := kbdStyle.Render("?") + tipStyle.Render(" shortcuts (empty)")

		var lines []string
		switch {
		case lineBudget <= 1:
			if mode != "" {
				lines = []string{mode}
			} else {
				lines = []string{title}
			}
		case lineBudget == 2:
			if mode != "" {
				lines = []string{mode, compactKeys}
			} else {
				lines = []string{title, compactKeys}
			}
		case lineBudget == 3 && mode != "":
			lines = []string{mode, actions, shortcuts}
		default:
			lines = []string{title}
			if mode != "" {
				lines = append(lines, mode)
			}
			if lineBudget-len(lines) >= 2 {
				lines = append(lines, actions, shortcuts)
			} else {
				lines = append(lines, compactKeys)
			}
		}
		for _, discovery := range []string{
			kbdStyle.Render("Shift+Tab") + tipStyle.Render(" modes"),
			kbdStyle.Render("/") + tipStyle.Render(" commands · ") + kbdStyle.Render("@") + tipStyle.Render(" files"),
			kbdStyle.Render("/quickstart") + tipStyle.Render(" guide"),
		} {
			if len(lines) >= lineBudget {
				break
			}
			lines = append(lines, discovery)
		}
		return joinWelcomeLines(width, lineBudget, lines)
	}

	if width < 60 || lineBudget < 14 {
		actions := kbdStyle.Render(m.keyLabel("Ctrl+P")) + tipStyle.Render(" actions · ")
		lines := []string{
			logoStyle.Render("Gokin") + versionStyle.Render("  "+version),
			actions + kbdStyle.Render("?") + tipStyle.Render(" shortcuts (empty)"),
			kbdStyle.Render("/") + tipStyle.Render(" commands · ") + kbdStyle.Render("@") +
				tipStyle.Render(" files · ") + kbdStyle.Render("/quickstart"),
			kbdStyle.Render("Shift+Tab") + tipStyle.Render(" cycles modes"),
		}
		if project := m.welcomeProjectSummary(); project != "" {
			lines = append(lines, pathStyle.Render(project))
		}
		if model := m.welcomeModel(width); model != "" {
			lines = append(lines, model)
		}
		if hint := m.welcomeCompactModeHint(); hint != "" {
			lines = append(lines, hint)
		}
		return joinWelcomeLines(width, lineBudget, lines)
	}

	// Bound the reading width on wide terminals. Each column fits even at
	// 60 cells, including both keyboard profiles and the longest mode name.
	span := min(width-2, 80)
	inset := strings.Repeat(" ", (width-span)/2)
	gap := 4
	left := (span - gap) / 2
	right := span - left - gap
	rule := lipgloss.NewStyle().Foreground(ColorBorder)
	heading := lipgloss.NewStyle().Foreground(ColorText).Bold(true)
	section := func(text string, cells int) string {
		return heading.Render(text) + "  " + rule.Render(strings.Repeat("─", cells-lipgloss.Width(text)-2))
	}
	keys := func(key, label string, align int) string {
		return padRight(kbdStyle.Render(key), align) + tipStyle.Render(label)
	}
	column := func(a, b string) string { return padRight(a, left+gap) + b }

	infoWidth := span - 24
	var info []string
	repo := statusBarProjectPath(m.displayWorkDir())
	name := safeKeyEntryText(m.projectName)
	if repo == "" {
		repo = name
	}
	if repo != "" {
		project := pathStyle.Render(truncateMiddleForWidth(repo, infoWidth))
		remaining := infoWidth - lipgloss.Width(project) - 3
		if name != "" && name != repo && remaining >= 10 {
			project += tipStyle.Render(" · " + truncateMiddleForWidth(name, remaining))
		}
		info = append(info, project)
	}
	if branch := safeKeyEntryText(m.gitBranch); branch != "" {
		branchStyle := lipgloss.NewStyle().Foreground(ColorSecondary)
		info = append(info, tipStyle.Render("branch: ")+branchStyle.Render(truncateMiddleForWidth(branch, infoWidth-8)))
	}
	if model := m.welcomeModel(infoWidth); model != "" {
		info = append(info, model)
	}

	var lines []string
	for i, part := range welcomeWordmark {
		line := logoStyle.Render(strings.TrimSpace(part))
		if len(info) > 0 {
			line = padRight(line, 20) + rule.Render("│")
			if i < len(info) {
				line += "   " + info[i]
			}
		}
		lines = append(lines, line)
	}
	lines = append(lines, versionStyle.Render(version), "",
		column(section("Quick tips", left), section("Session", right)),
		column(keys("/", "slash commands", 11), keys("/resume", "resume chat", 13)),
		column(keys("@", "to pin a file", 11), keys("/diff", "review edits", 13)),
		column(keys(m.keyLabel("Ctrl+S"), "settings", 11), keys("/context", "token usage", 13)),
		column(keys("Shift+Tab", "Normal/Plan/YOLO", 11), keys("/quickstart", "examples", 13)),
		"",
		keys(m.keyLabel("Ctrl+P"), " all actions", 0)+"    "+
			keys(m.keyLabel("Ctrl+K"), " model", 0)+"    "+keys("?", " shortcuts (empty)", 0),
	)
	if mode := m.welcomeModeHint(); mode != "" {
		if lipgloss.Width(mode) > span {
			mode = m.welcomeCompactModeHint()
		}
		lines = append(lines, "", mode)
	}
	for i, line := range lines {
		if line != "" {
			lines[i] = inset + line
		}
	}
	return joinWelcomeLines(width, lineBudget, lines)
}

// The configured provider is useful even when the same model can be served
// by several backends. Prefer the exact model tag to a long display label.
func (m Model) welcomeModel(width int) string {
	id := safeKeyEntryText(m.currentModel)
	provider := providerShortName(m.modelProvider)
	label := lipgloss.NewStyle().Foreground(ColorMuted)
	model := lipgloss.NewStyle().Foreground(ColorHighlight)
	if id == "" {
		return label.Render(truncateMiddleForWidth(provider, width))
	}
	if provider != "" && lipgloss.Width(provider+" · "+id) <= width {
		return label.Render(provider+" · ") + model.Render(id)
	}
	return model.Render(truncateMiddleForWidth(id, width))
}

// welcomeLineBudget reserves the composer/status area while remaining honest
// for one-to-three-row terminal announcements. The old two-row floor could
// make the component itself taller than a one-row terminal before the parent
// compositor cropped it.
func welcomeLineBudget(height int) int {
	if height <= 0 {
		return 20
	}
	return max(min(max(height-4, 2), height), 1)
}

// joinWelcomeLines is the welcome surface's geometry safety rail. Four rows
// are reserved for input and status; styled lines are ANSI-aware truncated so
// runtime metadata can never wrap the terminal.
func joinWelcomeLines(width, maxLines int, lines []string) string {
	maxLines = min(max(maxLines, 1), len(lines))
	lines = lines[:maxLines]
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

func (m Model) welcomeProjectSummary() string {
	parts := make([]string, 0, 2)
	// Branch is the most actionable project signal on the compact layout.
	// Put it before a long path so right-edge truncation cannot hide it.
	if branch := safeKeyEntryText(m.gitBranch); branch != "" {
		parts = append(parts, "branch: "+branch)
	}
	project := safeKeyEntryText(statusBarProjectPath(m.displayWorkDir()))
	name := safeKeyEntryText(m.projectName)
	if project != "" {
		if name != "" {
			project += " (" + name + ")"
		}
		parts = append(parts, project)
	} else if name != "" {
		parts = append(parts, name)
	}
	return strings.Join(parts, "  ·  ")
}

// welcomeModeHint renders the active mode on the recurring idle panel. Normal
// mode stays clean (no badge — the common case shouldn't carry chrome); for
// plan/YOLO it reuses the EXACT wording of the first-run box (welcomeModeBadge)
// so the two welcome surfaces can't drift in glyph or prose.
func (m Model) welcomeModeHint() string {
	if m.permissionsEnabled && m.sandboxEnabled && !m.planningModeEnabled {
		if !m.firstLaunchWelcomePending {
			return ""
		}
	}
	return m.welcomeModeBadge()
}

// welcomeCompactModeHint keeps the active safety contract legible in the
// dense/tiny layouts. First launch includes Normal too; recurring idle screens
// stay quiet in the ordinary protected mode.
func (m Model) welcomeCompactModeHint() string {
	planStyle := lipgloss.NewStyle().Foreground(ColorInfo).Bold(true)
	warningStyle := lipgloss.NewStyle().Foreground(ColorWarning).Bold(true)
	normalStyle := lipgloss.NewStyle().Foreground(ColorDim).Bold(true)

	switch {
	case m.planningModeEnabled:
		return planStyle.Render("✦ PLAN · read-only")
	case !m.permissionsEnabled && !m.sandboxEnabled:
		return warningStyle.Render("⚠ YOLO · SB off")
	case !m.permissionsEnabled:
		return warningStyle.Render("⚠ YOLO · SB on")
	case !m.sandboxEnabled:
		return warningStyle.Render("⚠ !SB · prompts on")
	case m.firstLaunchWelcomePending:
		return normalStyle.Render("● NORMAL · asks")
	default:
		return ""
	}
}
