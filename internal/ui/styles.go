package ui

import "charm.land/lipgloss/v2"

var (
	colorAccent = lipgloss.Color("39")
	colorGreen  = lipgloss.Color("42")
	colorYellow = lipgloss.Color("214")
	colorRed    = lipgloss.Color("203")
	colorMuted  = lipgloss.Color("244")
)

var (
	styleAccentBold  = lipgloss.NewStyle().Bold(true).Foreground(colorAccent)
	styleAccent      = lipgloss.NewStyle().Foreground(colorAccent)
	styleGreen       = lipgloss.NewStyle().Foreground(colorGreen)
	styleYellow      = lipgloss.NewStyle().Foreground(colorYellow)
	styleRed         = lipgloss.NewStyle().Foreground(colorRed)
	styleMuted       = lipgloss.NewStyle().Foreground(colorMuted)
	styleFaint       = lipgloss.NewStyle().Faint(true)
	styleHelpKey     = lipgloss.NewStyle().Bold(true).Foreground(colorMuted)
	styleCursorBlock = lipgloss.NewStyle().Reverse(true)
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
