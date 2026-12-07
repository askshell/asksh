package setup

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/paths"
)

type stepKind int

const (
	stepProvider stepKind = iota
	stepCustomURL
	stepCopilotAuth
	stepModel
	stepCustomModel
	stepKeyMode
	stepKeyValue
	stepReview
)

const maxVisibleModels = 8

var (
	headerStyle = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	titleStyle  = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true)
	selStyle    = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true)
	dimStyle    = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	greenStyle  = lipgloss.NewStyle().Foreground(lipgloss.Green)
	yellowStyle = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	redStyle    = lipgloss.NewStyle().Foreground(lipgloss.Red)
	panelStyle  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.BrightBlack).Padding(0, 1)
)

type textField struct {
	value       []rune
	cursor      int
	placeholder string
	masked      bool
}

func newTextField(initial, placeholder string, masked bool) textField {
	r := []rune(initial)
	return textField{
		value:       r,
		cursor:      len(r),
		placeholder: placeholder,
		masked:      masked,
	}
}

func (f *textField) String() string {
	return string(f.value)
}

func (f *textField) Insert(s string) {
	s = strings.NewReplacer("\r\n", "", "\r", "", "\n", "").Replace(s)
	runes := []rune(s)
	if len(runes) == 0 {
		return
	}
	next := make([]rune, 0, len(f.value)+len(runes))
	next = append(next, f.value[:f.cursor]...)
	next = append(next, runes...)
	next = append(next, f.value[f.cursor:]...)
	f.value = next
	f.cursor += len(runes)
}

func (f *textField) HandleKey(msg tea.KeyPressMsg) {
	k := msg.Key()
	switch msg.String() {
	case "backspace":
		if f.cursor > 0 {
			f.value = append(f.value[:f.cursor-1], f.value[f.cursor:]...)
			f.cursor--
		}
	case "delete":
		if f.cursor < len(f.value) {
			f.value = append(f.value[:f.cursor], f.value[f.cursor+1:]...)
		}
	case "left":
		if f.cursor > 0 {
			f.cursor--
		}
	case "right":
		if f.cursor < len(f.value) {
			f.cursor++
		}
	case "home", "ctrl+a":
		f.cursor = 0
	case "end", "ctrl+e":
		f.cursor = len(f.value)
	case "ctrl+u":
		f.value = append([]rune(nil), f.value[f.cursor:]...)
		f.cursor = 0
	case "ctrl+w":
		i := f.cursor
		for i > 0 && unicode.IsSpace(f.value[i-1]) {
			i--
		}
		for i > 0 && !unicode.IsSpace(f.value[i-1]) {
			i--
		}
		f.value = append(f.value[:i], f.value[f.cursor:]...)
		f.cursor = i
	case "space":
		f.Insert(" ")
	default:
		if k.Text != "" && (k.Mod == 0 || k.Mod == tea.ModShift) {
			f.Insert(k.Text)
		}
	}
}

func (f *textField) Render() string {
	cursorStyle := lipgloss.NewStyle().Reverse(true)
	if len(f.value) == 0 {
		ph := dimStyle.Italic(true).Render(f.placeholder)
		return cursorStyle.Render(" ") + ph
	}

	display := f.value
	if f.masked {
		display = make([]rune, len(f.value))
		for i := range display {
			display[i] = '•'
		}
	}

	before := string(display[:f.cursor])
	ch := " "
	after := ""
	if f.cursor < len(display) {
		ch = string(display[f.cursor])
		after = string(display[f.cursor+1:])
	}
	return before + cursorStyle.Render(ch) + after
}

type modelsFetchedMsg struct {
	gen    int
	models []ModelInfo
	err    error
}

type connectionTestMsg struct {
	err error
}

type copilotCheckAuthMsg struct {
	gen           int
	authenticated bool
}

type copilotDeviceCodeMsg struct {
	gen int
	dc  copilotauth.DeviceCode
	err error
}

type copilotAuthDoneMsg struct {
	gen int
	err error
}

type keyModeOption struct {
	mode  KeyMode
	label string
	hint  string
}

// Model is the Bubble Tea v2 model for the `asksh setup` onboarding wizard.
type Model struct {
	configPath string
	fileExists bool
	width      int

	step    stepKind
	history []stepKind

	presets     []Preset
	providerIdx int
	selected    Preset
	customURL   textField
	baseURL     string

	fetchModels        func(ctx context.Context, baseURL, apiKey string) ([]ModelInfo, error)
	copilotStore       *copilotauth.Store
	copilotFetchModels func(ctx context.Context, store *copilotauth.Store) ([]ModelInfo, error)
	copilotTestConn    func(ctx context.Context, store *copilotauth.Store) error
	copilotAuthGen     int
	copilotCtx         context.Context
	copilotCancel      context.CancelFunc
	copilotChecking    bool
	copilotRequesting  bool
	copilotPolling     bool
	copilotSignedIn    bool
	copilotDeviceCode  copilotauth.DeviceCode
	copilotAuthErr     string
	fetchGen           int
	modelsLoading  bool
	modelFetchErr  string
	modelNeedsAuth bool
	allModels      []ModelInfo
	filteredModels []ModelInfo
	modelFilter    textField
	modelIdx       int
	modelScroll    int
	customModel    textField
	chosenModel    string

	keyModeOpts           []keyModeOption
	keyModeIdx            int
	keyMode               KeyMode
	keyField              textField
	keyEnv                string
	keyCmd                *config.CommandSpec
	keyLiteral            string
	keyConfigured         bool
	returnToModelAfterKey bool

	validationErr string
	testingConn   bool
	testDone      bool
	testErr       error
	result        Result
}

// NewModel constructs an initialized setup wizard Model targeting configPath.
func NewModel(configPath string) *Model {
	_, err := os.Stat(configPath)
	return &Model{
		configPath: configPath,
		fileExists: err == nil,
		width:      80,
		step:       stepProvider,
		presets:    Presets(),
		keyModeOpts: []keyModeOption{
			{mode: KeyModeEnv, label: "Environment variable", hint: "Recommended"},
			{mode: KeyModeCmd, label: "Command", hint: "1Password / secret manager"},
			{mode: KeyModeLiteral, label: "Direct input", hint: "Saved in config.toml (0600)"},
			{mode: KeyModeNone, label: "No API key", hint: "Unauthenticated endpoint"},
		},
		fetchModels:        FetchModels,
		copilotStore:       copilotauth.NewDefaultStore(),
		copilotFetchModels: FetchCopilotModels,
		copilotTestConn:    TestCopilotConnection,
	}
}

// Result returns the wizard outcome after the program exits.
func (m *Model) Result() Result {
	return m.result
}

// Init satisfies tea.Model.
func (m *Model) Init() tea.Cmd {
	return nil
}

// Update handles Bubble Tea messages and drives wizard transitions.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		return m, nil

	case modelsFetchedMsg:
		if msg.gen != m.fetchGen || m.step != stepModel {
			return m, nil
		}
		m.modelsLoading = false
		if msg.err != nil || len(msg.models) == 0 {
			if msg.err != nil {
				m.modelFetchErr = msg.err.Error()
			} else {
				m.modelFetchErr = "endpoint returned no models"
			}
			m.modelNeedsAuth = !m.keyConfigured && isAuthError(msg.err)
			// Replace stepModel in-place so Esc goes straight back to the previous step.
			m.step = stepCustomModel
			m.customModel = newTextField("", m.customModelPlaceholder(), false)
			m.validationErr = ""
			return m, nil
		}
		m.modelFetchErr = ""
		m.modelNeedsAuth = false
		m.allModels = msg.models
		m.modelFilter = newTextField("", "Type to filter models…", false)
		m.applyModelFilter()
		return m, nil

	case connectionTestMsg:
		m.testingConn = false
		m.testDone = true
		m.testErr = msg.err
		return m, nil

	case copilotCheckAuthMsg:
		if msg.gen != m.copilotAuthGen || m.step != stepCopilotAuth {
			return m, nil
		}
		m.copilotChecking = false
		if msg.authenticated {
			m.copilotSignedIn = true
			m.cancelCopilotAuth()
			m.popStepReplace()
			return m, m.enterModelFetchStep()
		}
		m.copilotRequesting = true
		return m, requestCopilotDeviceCodeCmd(m.copilotCtx, msg.gen, m.copilotStore)

	case copilotDeviceCodeMsg:
		if msg.gen != m.copilotAuthGen || m.step != stepCopilotAuth {
			return m, nil
		}
		m.copilotRequesting = false
		if msg.err != nil {
			m.copilotAuthErr = msg.err.Error()
			return m, nil
		}
		m.copilotDeviceCode = msg.dc
		m.copilotPolling = true
		return m, pollCopilotAuthCmd(m.copilotCtx, msg.gen, m.copilotStore, msg.dc)

	case copilotAuthDoneMsg:
		if msg.gen != m.copilotAuthGen || m.step != stepCopilotAuth {
			return m, nil
		}
		m.copilotPolling = false
		m.cancelCopilotAuth()
		if msg.err != nil {
			m.copilotAuthErr = msg.err.Error()
			return m, nil
		}
		m.copilotSignedIn = true
		m.popStepReplace()
		return m, m.enterModelFetchStep()

	case tea.PasteMsg:
		switch m.step {
		case stepCustomURL:
			m.customURL.Insert(msg.Content)
		case stepModel:
			if !m.modelsLoading {
				m.modelFilter.Insert(msg.Content)
				m.applyModelFilter()
			}
		case stepCustomModel:
			m.customModel.Insert(msg.Content)
		case stepKeyValue:
			m.keyField.Insert(msg.Content)
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	keyStr := msg.String()
	if keyStr == "ctrl+c" {
		m.cancelCopilotAuth()
		m.result = Result{Saved: false, ConfigPath: m.configPath}
		return m, tea.Quit
	}

	if keyStr == "esc" {
		m.validationErr = ""
		if m.step == stepCopilotAuth {
			m.cancelCopilotAuth()
		}
		if m.step == stepModel && m.modelsLoading {
			m.modelsLoading = false
			m.fetchGen++
		}
		if len(m.history) == 0 {
			m.result = Result{Saved: false, ConfigPath: m.configPath}
			return m, tea.Quit
		}
		from := m.step
		prev := m.history[len(m.history)-1]
		m.history = m.history[:len(m.history)-1]
		m.step = prev

		if (from == stepModel || from == stepCustomModel) && (prev == stepKeyMode || prev == stepKeyValue) {
			m.returnToModelAfterKey = true
		} else if prev == stepProvider || prev == stepCustomURL {
			m.keyConfigured = m.selected.SkipKeyByDefault
			m.returnToModelAfterKey = false
		} else if (from == stepKeyMode || from == stepKeyValue) && (prev == stepModel || prev == stepCustomModel) {
			m.keyConfigured = m.selected.SkipKeyByDefault
			m.returnToModelAfterKey = false
		}
		return m, nil
	}

	switch m.step {
	case stepProvider:
		return m.handleProviderKey(keyStr)
	case stepCustomURL:
		return m.handleCustomURLKey(msg)
	case stepCopilotAuth:
		return m.handleCopilotAuthKey(keyStr)
	case stepModel:
		return m.handleModelKey(msg)
	case stepCustomModel:
		return m.handleCustomModelKey(msg)
	case stepKeyMode:
		return m.handleKeyModeKey(keyStr)
	case stepKeyValue:
		return m.handleKeyValueKey(msg)
	case stepReview:
		return m.handleReviewKey(keyStr)
	}
	return m, nil
}

func (m *Model) pushStep(next stepKind) {
	m.history = append(m.history, m.step)
	m.step = next
	m.validationErr = ""
}

func (m *Model) handleProviderKey(keyStr string) (tea.Model, tea.Cmd) {
	switch keyStr {
	case "up", "k":
		if m.providerIdx > 0 {
			m.providerIdx--
		}
	case "down", "j":
		if m.providerIdx+1 < len(m.presets) {
			m.providerIdx++
		}
	case "enter":
		p := m.presets[m.providerIdx]
		m.selected = p
		m.testDone = false
		m.testErr = nil
		m.keyConfigured = p.SkipKeyByDefault
		m.returnToModelAfterKey = false
		if p.SkipKeyByDefault {
			m.keyMode = KeyModeNone
		}

		if p.ID == "custom" {
			m.customURL = newTextField("", "https://api.example.com/v1", false)
			m.pushStep(stepCustomURL)
			return m, nil
		}

		m.baseURL = p.BaseURL
		if p.UsesCopilotOAuth {
			m.pushStep(stepCopilotAuth)
			return m, m.startCopilotAuth()
		}
		if len(p.StaticModels) > 0 {
			m.modelsLoading = false
			m.modelFetchErr = ""
			m.modelNeedsAuth = false
			m.allModels = append([]ModelInfo(nil), p.StaticModels...)
			m.modelFilter = newTextField("", "Type to filter models…", false)
			m.applyModelFilter()
			m.pushStep(stepModel)
			return m, nil
		}
		return m, m.enterModelFetchStep()
	}
	return m, nil
}

func (m *Model) handleCustomURLKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "enter" {
		raw := strings.TrimSpace(m.customURL.String())
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			m.validationErr = "Enter a valid http:// or https:// base URL."
			return m, nil
		}
		m.baseURL = raw
		m.keyConfigured = false
		m.returnToModelAfterKey = false
		return m, m.enterModelFetchStep()
	}
	m.validationErr = ""
	m.customURL.HandleKey(msg)
	return m, nil
}

func (m *Model) enterModelFetchStep() tea.Cmd {
	m.fetchGen++
	gen := m.fetchGen
	m.modelsLoading = true
	m.modelFetchErr = ""
	m.modelNeedsAuth = false
	m.allModels = nil
	m.filteredModels = nil
	m.modelIdx = 0
	m.modelScroll = 0
	m.pushStep(stepModel)

	fetchFn := m.fetchModels
	copilotFetchFn := m.copilotFetchModels
	copilotStore := m.copilotStore
	usesCopilotOAuth := m.selected.UsesCopilotOAuth
	baseURL := m.baseURL
	keyConfigured := m.keyConfigured
	defaultEnv := m.selected.DefaultEnv
	res := m.buildResult(false)

	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		if usesCopilotOAuth {
			if copilotFetchFn == nil {
				copilotFetchFn = FetchCopilotModels
			}
			models, err := copilotFetchFn(ctx, copilotStore)
			return modelsFetchedMsg{gen: gen, models: models, err: err}
		}

		var apiKey string
		if keyConfigured {
			resolved, err := res.SecretSource().Resolve(ctx)
			if err != nil {
				return modelsFetchedMsg{gen: gen, err: err}
			}
			apiKey = resolved
		} else if defaultEnv != "" {
			apiKey = strings.TrimSpace(os.Getenv(defaultEnv))
		}

		models, err := fetchFn(ctx, baseURL, apiKey)
		return modelsFetchedMsg{gen: gen, models: models, err: err}
	}
}

func (m *Model) startCopilotAuth() tea.Cmd {
	m.cancelCopilotAuth()
	m.copilotAuthGen++
	gen := m.copilotAuthGen
	ctx, cancel := context.WithCancel(context.Background())
	m.copilotCtx = ctx
	m.copilotCancel = cancel
	m.copilotChecking = true
	m.copilotRequesting = false
	m.copilotPolling = false
	m.copilotSignedIn = false
	m.copilotDeviceCode = copilotauth.DeviceCode{}
	m.copilotAuthErr = ""

	store := m.copilotStore
	return func() tea.Msg {
		if store == nil {
			store = copilotauth.NewDefaultStore()
		}
		_, _, err := store.Resolve(ctx, "", "", false)
		return copilotCheckAuthMsg{gen: gen, authenticated: err == nil}
	}
}

func (m *Model) cancelCopilotAuth() {
	m.copilotAuthGen++
	if m.copilotCancel != nil {
		m.copilotCancel()
		m.copilotCancel = nil
	}
	m.copilotCtx = nil
}

func (m *Model) popStepReplace() {
	if n := len(m.history); n > 0 {
		m.step = m.history[n-1]
		m.history = m.history[:n-1]
	}
}

func (m *Model) handleCopilotAuthKey(keyStr string) (tea.Model, tea.Cmd) {
	if m.copilotAuthErr != "" && (keyStr == "r" || keyStr == "enter") {
		return m, m.startCopilotAuth()
	}
	return m, nil
}

func requestCopilotDeviceCodeCmd(ctx context.Context, gen int, store *copilotauth.Store) tea.Cmd {
	return func() tea.Msg {
		if store == nil {
			store = copilotauth.NewDefaultStore()
		}
		if ctx == nil {
			ctx = context.Background()
		}
		dc, err := store.RequestDeviceCode(ctx, copilotauth.DefaultGitHubHost)
		return copilotDeviceCodeMsg{gen: gen, dc: dc, err: err}
	}
}

func pollCopilotAuthCmd(ctx context.Context, gen int, store *copilotauth.Store, dc copilotauth.DeviceCode) tea.Cmd {
	return func() tea.Msg {
		if store == nil {
			store = copilotauth.NewDefaultStore()
		}
		if ctx == nil {
			ctx = context.Background()
		}
		oauthToken, err := store.PollAccessToken(ctx, copilotauth.DefaultGitHubHost, dc)
		if err != nil {
			return copilotAuthDoneMsg{gen: gen, err: err}
		}
		st, err := store.ExchangeToken(ctx, copilotauth.DefaultGitHubHost, oauthToken)
		if err != nil {
			return copilotAuthDoneMsg{gen: gen, err: err}
		}
		state := copilotauth.AuthState{
			GitHubHost:   copilotauth.DefaultGitHubHost,
			OAuthToken:   oauthToken,
			CopilotToken: st.Token,
			APIBaseURL:   st.APIBaseURL,
			ExpiresAt:    st.ExpiresAt,
		}
		if existing, loadErr := store.Load(); loadErr == nil && len(existing.ModelEndpoints) > 0 {
			state.ModelEndpoints = existing.ModelEndpoints
		}
		if err := store.Save(state); err != nil {
			return copilotAuthDoneMsg{gen: gen, err: err}
		}
		return copilotAuthDoneMsg{gen: gen}
	}
}

func (m *Model) handleModelKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.modelsLoading {
		return m, nil
	}

	totalItems := len(m.filteredModels) + 1
	switch msg.String() {
	case "up":
		if m.modelIdx > 0 {
			m.modelIdx--
			if m.modelIdx < m.modelScroll {
				m.modelScroll = m.modelIdx
			}
		}
		return m, nil

	case "down":
		if m.modelIdx+1 < totalItems {
			m.modelIdx++
			if m.modelIdx >= m.modelScroll+maxVisibleModels {
				m.modelScroll = m.modelIdx - maxVisibleModels + 1
			}
		}
		return m, nil

	case "pgup":
		m.modelIdx = max(0, m.modelIdx-maxVisibleModels)
		m.modelScroll = max(0, min(m.modelScroll, m.modelIdx))
		return m, nil

	case "pgdown":
		m.modelIdx = min(totalItems-1, m.modelIdx+maxVisibleModels)
		if m.modelIdx >= m.modelScroll+maxVisibleModels {
			m.modelScroll = m.modelIdx - maxVisibleModels + 1
		}
		return m, nil

	case "enter":
		if len(m.filteredModels) == 0 {
			typed := strings.TrimSpace(m.modelFilter.String())
			if typed != "" {
				m.chosenModel = typed
				m.advanceAfterModel()
				return m, nil
			}
		}
		if m.modelIdx >= len(m.filteredModels) {
			m.modelFetchErr = ""
			m.modelNeedsAuth = false
			m.customModel = newTextField(strings.TrimSpace(m.modelFilter.String()), m.customModelPlaceholder(), false)
			m.pushStep(stepCustomModel)
			return m, nil
		}
		m.chosenModel = m.filteredModels[m.modelIdx].ID
		m.advanceAfterModel()
		return m, nil
	}

	m.modelFilter.HandleKey(msg)
	m.applyModelFilter()
	return m, nil
}

func (m *Model) handleCustomModelKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "tab":
		if m.modelNeedsAuth {
			m.returnToModelAfterKey = true
			m.keyModeIdx = 0
			m.pushStep(stepKeyMode)
			return m, nil
		}
	case "enter":
		val := strings.TrimSpace(m.customModel.String())
		if val == "" {
			m.validationErr = "Model ID cannot be empty."
			return m, nil
		}
		m.chosenModel = val
		m.advanceAfterModel()
		return m, nil
	}
	m.validationErr = ""
	m.customModel.HandleKey(msg)
	return m, nil
}

func (m *Model) advanceAfterModel() {
	m.testDone = false
	m.testErr = nil
	if m.selected.SkipKeyByDefault || m.keyConfigured {
		m.pushStep(stepReview)
		return
	}
	m.keyModeIdx = 0
	m.pushStep(stepKeyMode)
}

func (m *Model) handleKeyModeKey(keyStr string) (tea.Model, tea.Cmd) {
	switch keyStr {
	case "up", "k":
		if m.keyModeIdx > 0 {
			m.keyModeIdx--
		}
	case "down", "j":
		if m.keyModeIdx+1 < len(m.keyModeOpts) {
			m.keyModeIdx++
		}
	case "enter":
		chosen := m.keyModeOpts[m.keyModeIdx].mode
		m.keyMode = chosen
		m.testDone = false
		m.testErr = nil

		switch chosen {
		case KeyModeNone:
			return m, m.finishKeyStep()
		case KeyModeEnv:
			initial := m.selected.DefaultEnv
			if initial == "" {
				initial = "OPENAI_API_KEY"
			}
			m.keyField = newTextField(initial, "API_KEY_ENV_VAR", false)
			m.pushStep(stepKeyValue)
		case KeyModeCmd:
			m.keyField = newTextField("", "op read op://Private/Provider/credential", false)
			m.pushStep(stepKeyValue)
		case KeyModeLiteral:
			m.keyField = newTextField("", "sk-...", true)
			m.pushStep(stepKeyValue)
		}
	}
	return m, nil
}

func (m *Model) handleKeyValueKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "enter" {
		raw := strings.TrimSpace(m.keyField.String())
		switch m.keyMode {
		case KeyModeEnv:
			if raw == "" || strings.ContainsAny(raw, " \t") {
				m.validationErr = "Enter a valid environment variable name."
				return m, nil
			}
			m.keyEnv = raw
		case KeyModeCmd:
			spec, err := ParseCommandLine(raw)
			if err != nil {
				m.validationErr = err.Error()
				return m, nil
			}
			m.keyCmd = spec
		case KeyModeLiteral:
			if raw == "" {
				m.validationErr = "API key cannot be empty."
				return m, nil
			}
			m.keyLiteral = raw
		}
		m.testDone = false
		m.testErr = nil
		return m, m.finishKeyStep()
	}
	m.validationErr = ""
	m.keyField.HandleKey(msg)
	return m, nil
}

func (m *Model) finishKeyStep() tea.Cmd {
	m.keyConfigured = true
	if m.returnToModelAfterKey {
		m.returnToModelAfterKey = false
		return m.enterModelFetchStep()
	}
	m.pushStep(stepReview)
	return nil
}

func (m *Model) applyModelFilter() {
	terms := strings.Fields(strings.ToLower(m.modelFilter.String()))
	if len(terms) == 0 {
		m.filteredModels = append([]ModelInfo(nil), m.allModels...)
	} else {
		m.filteredModels = m.filteredModels[:0]
		for _, item := range m.allModels {
			haystack := strings.ToLower(item.ID + " " + item.Name)
			matched := true
			for _, term := range terms {
				if !strings.Contains(haystack, term) {
					matched = false
					break
				}
			}
			if matched {
				m.filteredModels = append(m.filteredModels, item)
			}
		}
	}
	m.modelIdx = 0
	m.modelScroll = 0
}

func (m *Model) customModelPlaceholder() string {
	switch m.selected.ID {
	case "deepseek":
		return "deepseek-flash"
	case "opencode-go":
		return "deepseek-v4.1-flash"
	case "opencode-zen":
		return "claude-sonnet-4-6"
	case "openrouter":
		return "anthropic/claude-sonnet-4"
	case "copilot":
		return "claude-sonnet-4"
	default:
		return "model-id"
	}
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "authentication failed") ||
		strings.Contains(msg, "HTTP 401") ||
		strings.Contains(msg, "HTTP 403")
}

func (m *Model) handleReviewKey(keyStr string) (tea.Model, tea.Cmd) {
	switch keyStr {
	case "t":
		if m.testingConn {
			return m, nil
		}
		m.testingConn = true
		m.testDone = false
		m.testErr = nil
		res := m.buildResult(false)
		return m, testConnectionCmd(res, m.copilotStore, m.copilotTestConn)

	case "enter":
		res := m.buildResult(true)
		if err := WriteConfig(m.configPath, res); err != nil {
			m.validationErr = err.Error()
			return m, nil
		}
		m.result = res
		return m, tea.Quit
	}
	return m, nil
}

func (m *Model) buildResult(saved bool) Result {
	return Result{
		Saved:        saved,
		ConfigPath:   m.configPath,
		Provider:     m.selected.Provider,
		ProviderName: m.selected.Name,
		BaseURL:      m.baseURL,
		Model:        m.chosenModel,
		KeyMode:      m.keyMode,
		KeyEnv:       m.keyEnv,
		KeyCmd:       m.keyCmd,
		KeyLiteral:   m.keyLiteral,
	}
}

func testConnectionCmd(res Result, store *copilotauth.Store, copilotTest func(context.Context, *copilotauth.Store) error) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if res.Provider == string(llm.ProviderCopilot) {
			if copilotTest == nil {
				copilotTest = TestCopilotConnection
			}
			return connectionTestMsg{err: copilotTest(ctx, store)}
		}
		apiKey, err := res.SecretSource().Resolve(ctx)
		if err != nil {
			return connectionTestMsg{err: err}
		}
		return connectionTestMsg{err: TestConnection(ctx, res.BaseURL, apiKey, res.Model)}
	}
}

// View renders the current wizard step inline.
func (m *Model) View() tea.View {
	boxWidth := max(52, min(84, m.width-2))
	stepNum, totalSteps := m.stepProgress()

	header := fmt.Sprintf("  asksh setup  (%d/%d)", stepNum, totalSteps)
	if m.selected.Name != "" && m.step != stepProvider {
		header += "  " + m.selected.Name
	}

	var body strings.Builder
	var footer string

	switch m.step {
	case stepProvider:
		body.WriteString(titleStyle.Render("Choose your LLM provider") + "\n\n")
		for i, p := range m.presets {
			prefix := "  "
			name := padRight(p.Name, 16)
			if i == m.providerIdx {
				prefix = selStyle.Render("› ")
				name = selStyle.Render(name)
			}
			fmt.Fprintf(&body, "%s%s %s\n", prefix, name, dimStyle.Render(p.Description))
		}
		footer = "[↑/↓] Move  [Enter] Select  [Esc] Cancel"

	case stepCustomURL:
		body.WriteString(titleStyle.Render("Enter your OpenAI-compatible base URL") + "\n\n")
		body.WriteString(m.customURL.Render() + "\n")
		footer = "[Enter] Continue  [Esc] Back"

	case stepCopilotAuth:
		body.WriteString(titleStyle.Render("Sign in to GitHub Copilot") + "\n\n")
		switch {
		case m.copilotChecking:
			body.WriteString(dimStyle.Render("Checking existing GitHub Copilot credentials…") + "\n")
			footer = "[Esc] Back"
		case m.copilotRequesting:
			body.WriteString(dimStyle.Render("Requesting device code from GitHub…") + "\n")
			footer = "[Esc] Back"
		case m.copilotAuthErr != "":
			body.WriteString(redStyle.Render("✗ "+m.copilotAuthErr) + "\n")
			footer = "[r] Retry  [Esc] Back"
		case m.copilotPolling:
			body.WriteString("Open this URL in your browser and enter the code below:\n\n")
			fmt.Fprintf(&body, "  %s %s\n", dimStyle.Render(padRight("URL", 8)), m.copilotDeviceCode.VerificationURI)
			fmt.Fprintf(&body, "  %s %s\n\n", dimStyle.Render(padRight("Code", 8)), selStyle.Render(m.copilotDeviceCode.UserCode))
			body.WriteString(dimStyle.Render("Waiting for authorization…") + "\n")
			footer = "[Esc] Cancel"
		default:
			footer = "[Esc] Back"
		}

	case stepModel:
		body.WriteString(titleStyle.Render("Choose a default model") + "\n\n")
		if m.modelsLoading {
			source := m.baseURL
			if m.selected.UsesCopilotOAuth {
				source = "GitHub Copilot"
			}
			body.WriteString(dimStyle.Render("Fetching models from "+source+"…") + "\n")
			footer = "[Esc] Back"
			break
		}

		countLabel := fmt.Sprintf("%d / %d models", len(m.filteredModels), len(m.allModels))
		body.WriteString(dimStyle.Render("Filter: ") + m.modelFilter.Render() + "  " + dimStyle.Render("("+countLabel+")") + "\n\n")

		totalItems := len(m.filteredModels) + 1
		end := min(totalItems, m.modelScroll+maxVisibleModels)
		maxIDWidth := max(20, min(36, boxWidth-24))

		for idx := m.modelScroll; idx < end; idx++ {
			prefix := "  "
			selected := idx == m.modelIdx
			if selected {
				prefix = selStyle.Render("› ")
			}

			if idx == len(m.filteredModels) {
				label := "Custom model ID…"
				if selected {
					label = selStyle.Render(label)
				}
				fmt.Fprintf(&body, "%s%s\n", prefix, label)
				continue
			}

			item := m.filteredModels[idx]
			if item.Name != "" {
				idCol := padRight(truncateRunes(item.ID, maxIDWidth), maxIDWidth)
				if selected {
					idCol = selStyle.Render(idCol)
				}
				descMax := max(10, boxWidth-maxIDWidth-8)
				desc := truncateRunes(item.Name, descMax)
				fmt.Fprintf(&body, "%s%s %s\n", prefix, idCol, dimStyle.Render(desc))
			} else {
				id := truncateRunes(item.ID, boxWidth-6)
				if selected {
					id = selStyle.Render(id)
				}
				fmt.Fprintf(&body, "%s%s\n", prefix, id)
			}
		}

		if len(m.filteredModels) == 0 && strings.TrimSpace(m.modelFilter.String()) != "" {
			footer = "[Enter] Use typed model ID  [Esc] Back"
		} else {
			footer = "[Type] Filter  [↑/↓] Move  [Enter] Select  [Esc] Back"
		}

	case stepCustomModel:
		body.WriteString(titleStyle.Render("Enter the model ID") + "\n\n")
		if m.modelNeedsAuth {
			body.WriteString(yellowStyle.Render("! "+m.selected.Name+" requires an API key to list models.") + "\n")
			body.WriteString(dimStyle.Render("  Type a model ID below, or press [Tab] to set your API key first.") + "\n\n")
			footer = "[Enter] Continue  [Tab] Set API key & fetch models  [Esc] Back"
		} else {
			if m.modelFetchErr != "" {
				body.WriteString(yellowStyle.Render("! Could not fetch model list ("+truncateRunes(m.modelFetchErr, boxWidth-8)+")") + "\n\n")
			}
			footer = "[Enter] Continue  [Esc] Back"
		}
		body.WriteString(m.customModel.Render() + "\n")

	case stepKeyMode:
		body.WriteString(titleStyle.Render("How should asksh load your API key?") + "\n\n")
		for i, opt := range m.keyModeOpts {
			prefix := "  "
			label := padRight(opt.label, 22)
			if i == m.keyModeIdx {
				prefix = selStyle.Render("› ")
				label = selStyle.Render(label)
			}
			hint := opt.hint
			if opt.mode == KeyModeEnv && m.selected.DefaultEnv != "" {
				hint = "Recommended — $" + m.selected.DefaultEnv
			}
			fmt.Fprintf(&body, "%s%s %s\n", prefix, label, dimStyle.Render("("+hint+")"))
		}
		footer = "[↑/↓] Move  [Enter] Select  [Esc] Back"

	case stepKeyValue:
		switch m.keyMode {
		case KeyModeEnv:
			body.WriteString(titleStyle.Render("Environment variable name") + "\n\n")
			body.WriteString(m.keyField.Render() + "\n")
			envName := strings.TrimSpace(m.keyField.String())
			if envName != "" {
				if os.Getenv(envName) != "" {
					body.WriteString("\n" + greenStyle.Render("✓ "+envName+" is set in this shell"))
				} else {
					body.WriteString("\n" + yellowStyle.Render("! "+envName+" is not currently set — remember to export it"))
				}
			}
		case KeyModeCmd:
			body.WriteString(titleStyle.Render("Command to fetch API key") + "\n\n")
			body.WriteString(m.keyField.Render() + "\n")
		case KeyModeLiteral:
			body.WriteString(titleStyle.Render("Enter API key (saved with 0600 permissions)") + "\n\n")
			body.WriteString(m.keyField.Render() + "\n")
		}
		footer = "[Enter] Continue  [Esc] Back"

	case stepReview:
		body.WriteString(titleStyle.Render("Review configuration") + "\n\n")
		disp := paths.DisplayFromHome(m.configPath)
		if m.fileExists {
			fmt.Fprintf(&body, "Config file: %s %s\n\n", disp, yellowStyle.Render("(exists — will overwrite)"))
		} else {
			fmt.Fprintf(&body, "Config file: %s\n\n", disp)
		}
		fmt.Fprintf(&body, "  %s %s\n", dimStyle.Render(padRight("Provider", 10)), m.selected.Name)
		if strings.TrimSpace(m.baseURL) != "" {
			fmt.Fprintf(&body, "  %s %s\n", dimStyle.Render(padRight("Base URL", 10)), m.baseURL)
		}
		fmt.Fprintf(&body, "  %s %s\n", dimStyle.Render(padRight("Model", 10)), m.chosenModel)
		if m.selected.UsesCopilotOAuth {
			fmt.Fprintf(&body, "  %s GitHub OAuth (%s)\n", dimStyle.Render(padRight("Auth", 10)), greenStyle.Render("✓ signed in"))
		} else {
			fmt.Fprintf(&body, "  %s %s\n", dimStyle.Render(padRight("API Key", 10)), m.reviewKeySummary())
		}

		if m.testingConn {
			body.WriteString("\n  " + dimStyle.Render("Testing connection..."))
		} else if m.testDone {
			if m.testErr == nil {
				body.WriteString("\n  " + greenStyle.Render("✓ Connection verified"))
			} else {
				body.WriteString("\n  " + redStyle.Render("✗ "+m.testErr.Error()))
			}
		}
		footer = "[Enter] Save  [t] Test connection  [Esc] Back"
	}

	if m.validationErr != "" {
		body.WriteString("\n" + redStyle.Render("! "+m.validationErr))
	}

	panel := panelStyle.Width(boxWidth).Render(strings.TrimRight(body.String(), "\n"))
	return tea.NewView(headerStyle.Render(header) + "\n" + panel + "\n" + dimStyle.Render("  "+footer))
}

func padRight(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 1 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen-1]) + "…"
}

func (m *Model) stepProgress() (int, int) {
	if m.selected.UsesCopilotOAuth {
		switch m.step {
		case stepProvider:
			return 1, 4
		case stepCopilotAuth:
			return 2, 4
		case stepModel, stepCustomModel:
			return 3, 4
		case stepReview:
			return 4, 4
		}
	}
	if m.selected.SkipKeyByDefault {
		switch m.step {
		case stepProvider, stepCustomURL:
			return 1, 3
		case stepModel, stepCustomModel:
			return 2, 3
		case stepReview:
			return 3, 3
		}
	}
	switch m.step {
	case stepProvider, stepCustomURL:
		return 1, 4
	case stepModel, stepCustomModel:
		return 2, 4
	case stepKeyMode, stepKeyValue:
		return 3, 4
	case stepReview:
		return 4, 4
	default:
		return 1, 4
	}
}

func (m *Model) reviewKeySummary() string {
	switch m.keyMode {
	case KeyModeEnv:
		if os.Getenv(m.keyEnv) != "" {
			return fmt.Sprintf("env: %s (%s)", m.keyEnv, greenStyle.Render("✓ set"))
		}
		return fmt.Sprintf("env: %s (%s)", m.keyEnv, yellowStyle.Render("not set"))
	case KeyModeCmd:
		if m.keyCmd == nil {
			return "cmd"
		}
		return fmt.Sprintf("cmd: %s %s", m.keyCmd.Run, strings.Join(m.keyCmd.Args, " "))
	case KeyModeLiteral:
		return "literal (••••••••)"
	case KeyModeNone:
		return "none"
	default:
		return ""
	}
}

// Run launches the interactive setup wizard in inline mode.
func Run(configPath string) (Result, error) {
	p := tea.NewProgram(NewModel(configPath))
	final, err := p.Run()
	if err != nil {
		return Result{Saved: false, ConfigPath: configPath}, err
	}
	if m, ok := final.(*Model); ok {
		return m.Result(), nil
	}
	return Result{Saved: false, ConfigPath: configPath}, nil
}

// ShellHookHint returns the rc file path and shell snippet for the user's detected shell.
func ShellHookHint(shellName string) (rcFile, snippet string) {
	switch strings.ToLower(strings.TrimSpace(shellName)) {
	case "zsh":
		return "~/.zshrc", `eval "$(asksh init zsh)"`
	case "bash":
		return "~/.bashrc", `eval "$(asksh init bash)"`
	case "fish":
		return "~/.config/fish/config.fish", `asksh init fish | source`
	default:
		return "your shell rc file", `eval "$(asksh init bash)"`
	}
}
