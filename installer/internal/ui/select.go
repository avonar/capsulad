package ui

import (
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/bubbles/list"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
)

type selectItem struct {
	title   string
	checked bool
}

func (i selectItem) Title() string       { return i.title }
func (i selectItem) Description() string { return "" }
func (i selectItem) FilterValue() string { return i.title }

// bubbleSelect is a compact Bubbles list used as a checkbox selector. Filtering,
// pagination, the title and the status bar stay off; the list is sized to its
// items so it nests cleanly in a form. Cursor movement is handled by list.Model;
// the screen space key commits the focused row, so moving the cursor alone
// never changes a checked option.
type bubbleSelect struct {
	model list.Model
	items []selectItem
	sig   string
}

// selectDelegate renders one row with the same pointer and checkbox columns as
// the options form and the app picker. The active list's cursor row is
// highlighted; rows in other lists keep only their pointer and check state.
type selectDelegate struct {
	focused bool
}

func (d selectDelegate) Render(w io.Writer, m list.Model, index int, item list.Item) {
	row, _ := item.(selectItem)
	current := index == m.Index()
	pointer := "  "
	if current && d.focused {
		pointer = "▸ "
	}
	textStyle := subtitleStyle
	if row.checked {
		textStyle = itemStyle
	}
	if current && d.focused {
		fmt.Fprint(w, selectedStyle.Render(pointer)+checkbox(row.checked)+" "+selectedStyle.Render(row.title))
		return
	}
	fmt.Fprint(w, valueStyle.Render(pointer)+checkbox(row.checked)+" "+textStyle.Render(row.title))
}

func (d selectDelegate) Height() int                         { return 1 }
func (d selectDelegate) Spacing() int                        { return 0 }
func (d selectDelegate) Update(tea.Msg, *list.Model) tea.Cmd { return nil }

func newBubbleSelect() bubbleSelect {
	l := list.New(nil, selectDelegate{}, 40, 12)
	l.SetShowTitle(false)
	l.SetShowFilter(false)
	l.SetFilteringEnabled(false)
	l.SetShowStatusBar(false)
	l.SetShowPagination(false)
	l.SetShowHelp(false)
	l.DisableQuitKeybindings()
	return bubbleSelect{model: l}
}

func (s *bubbleSelect) setItems(items []selectItem, index int) {
	var sig strings.Builder
	for _, item := range items {
		sig.WriteString(item.title)
		if item.checked {
			sig.WriteByte('1')
		} else {
			sig.WriteByte('0')
		}
		sig.WriteByte(0)
	}
	sigValue := sig.String()
	changed := sigValue != s.sig
	if changed {
		values := make([]list.Item, len(items))
		for i, item := range items {
			values[i] = item
		}
		s.model.SetItems(values)
		s.sig = sigValue
	}
	s.items = items
	if len(items) == 0 {
		return
	}
	if index < 0 {
		index = 0
	}
	if index >= len(items) {
		index = len(items) - 1
	}
	if changed || s.model.Index() < 0 || s.model.Index() >= len(items) {
		s.model.Select(index)
	}
}

func (s *bubbleSelect) index() int {
	if len(s.items) == 0 {
		return 0
	}
	index := s.model.Index()
	if index < 0 {
		return 0
	}
	if index >= len(s.items) {
		return len(s.items) - 1
	}
	return index
}

// Update routes cursor keys through the embedded Bubbles list.Model.
func (s *bubbleSelect) Update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	s.model, cmd = s.model.Update(msg)
	return cmd
}

func (s *bubbleSelect) nav(k tea.KeyMsg) bool {
	switch k.String() {
	case "up", "down", "j", "k", "home", "end", "pgup", "pgdown":
		s.Update(k)
		return true
	}
	return false
}

func (s *bubbleSelect) selectIndex(index int) {
	if len(s.items) == 0 {
		return
	}
	if index < 0 {
		index = 0
	}
	if index >= len(s.items) {
		index = len(s.items) - 1
	}
	s.model.Select(index)
}

func (s *bubbleSelect) view(width int, focused bool) string {
	if len(s.items) == 0 {
		return ""
	}
	height := min(len(s.items), 12)
	s.model.SetSize(max(10, width), max(1, height))

	s.model.SetDelegate(selectDelegate{focused: focused})
	return strings.TrimRight(s.model.View(), "\n")
}

func (m *model) resetListCursors() {
	m.langSelect.selectIndex(int(m.lang))
	productIndex := 0
	if !m.fatCapsula {
		productIndex = 1
	}
	m.productSelect.selectIndex(productIndex)
	m.firmwareSelect.selectIndex(m.firmwareIx)
	m.passSelect.selectIndex(int(m.passMode))
	m.adbSelect.selectIndex(m.addrRow)
	m.wifiSelect.selectIndex(m.wifiIx)
	m.appsSelect.selectIndex(m.appIx)
}

func (m *model) syncSelects() {
	m.langSelect.setItems([]selectItem{
		{title: m.cat.langEnglish, checked: m.lang == langEN},
		{title: m.cat.langRussian, checked: m.lang == langRU},
	}, int(m.lang))
	productIndex := 0
	if !m.fatCapsula {
		productIndex = 1
	}
	m.productSelect.setItems([]selectItem{
		{title: m.cat.deviceOriginal, checked: productIndex == 0},
		{title: m.cat.deviceMini, checked: productIndex == 1},
	}, productIndex)
	firmwareIndex := m.firmwareIx
	if firmwareIndex < 0 || firmwareIndex > 1 {
		firmwareIndex = 0
	}
	m.firmwareSelect.setItems([]selectItem{
		{title: m.cat.firmwareStock, checked: firmwareIndex == 0},
		{title: m.cat.firmwareAlpine, checked: firmwareIndex == 1},
	}, firmwareIndex)

	passItems := []selectItem{
		{title: fmt.Sprintf("%s  (%s)", m.cat.passGenerate, m.cat.passRecommended), checked: m.passMode == passGenerate},
		{title: m.cat.passCustom, checked: m.passMode == passCustom},
	}
	if m.authState.Configured {
		passItems = append(passItems, selectItem{title: m.cat.passKeep, checked: m.passMode == passKeep})
	}
	passIndex := int(m.passMode)
	if passIndex >= len(passItems) {
		passIndex = -1
	}
	m.passSelect.setItems(passItems, passIndex)

	adbIndex := m.addrRow
	if adbIndex < 0 || adbIndex > len(m.adbDevices) {
		adbIndex = -1
	}
	adbItems := make([]selectItem, len(m.adbDevices))
	for i, d := range m.adbDevices {
		adbItems[i] = selectItem{title: m.adbRowLabel(d), checked: i == adbIndex}
	}
	if m.firmware == device.FirmwareStock {
		adbItems = append(adbItems, selectItem{title: m.cat.adbUseTCP, checked: adbIndex == len(m.adbDevices)})
	}
	m.adbSelect.setItems(adbItems, adbIndex)

	wifiItems := make([]selectItem, len(m.networks))
	for i, n := range m.networks {
		wifiItems[i] = selectItem{
			title:   fmt.Sprintf("%s  %s  %d dBm  %s", cleanLine(n.SSID), m.securityLabel(n.Security), n.SignalDBM, m.signalLabel(n.SignalDBM)),
			checked: i == m.wifiIx,
		}
	}
	wifiIndex := m.wifiIx
	if wifiIndex < 0 || wifiIndex >= len(wifiItems) {
		wifiIndex = -1
	}
	m.wifiSelect.setItems(wifiItems, wifiIndex)

	m.buildAppItems()
}

const (
	appNameWidth = 18
	appDescWidth = 56
)

// clipText keeps one menu row bounded. Package descriptions are full prose;
// the selection screen only has room for a preview.
func clipText(s string, width int) string {
	s = cleanLine(s)
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	cut := strings.TrimRight(ansi.Truncate(s, width-1, ""), " ")
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return cut + "…"
}

func (m *model) buildAppItems() {
	appItems := make([]selectItem, len(install.Catalogue))
	for i, a := range install.Catalogue {
		name := clipText(m.appName(a), appNameWidth)
		desc := clipText(m.appDescription(a), appDescWidth)
		appItems[i] = selectItem{
			title:   fmt.Sprintf("%-*s %s", appNameWidth, name, desc),
			checked: m.appSelected[a.ID],
		}
	}
	m.appsSelect.setItems(appItems, m.appIx)
}
