package output

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/synthient/cli/internal/options"
	"github.com/synthient/synthient-go"
)

// The legacy* functions below are the implementation this package had before
// output was buffered. The tests check that the current implementation
// writes exactly the same bytes, and the benchmarks measure the speedup.

func legacyWriteLine(out *os.File, v ...any) {
	writer := colorprofile.NewWriter(out, os.Environ())
	writer.Profile = detectProfile(out)
	_, err := fmt.Fprintln(writer, v...)
	if err != nil {
		panic(err)
	}
}

func legacyHeader(out *os.File, styles Styles, title string, detail ...any) {
	if len(detail) == 0 {
		legacyWriteLine(out, fmt.Sprintf("%s  %s", styles.Accent.Render("◆"), styles.Title.Render(title)))
		return
	}
	legacyWriteLine(out, fmt.Sprintf("%s  %s %s", styles.Accent.Render("◆"), styles.Title.Render(title), styles.Warm.Render(fmt.Sprint(detail...))))
}

func legacyDivider(out *os.File, styles Styles) {
	legacyWriteLine(out, styles.Frame.Render("│"))
}

func legacyMarkLine(out *os.File, mark lipgloss.Style, symbol string, message lipgloss.Style, text string) {
	legacyWriteLine(out, fmt.Sprintf("%s  %s", mark.Render(symbol), message.Render(text)))
}

func legacyBlockOutput(b Block, out *os.File, styles Styles, indentation int, final bool) {
	maxKeyLength := 0
	for _, v := range b.Values {
		if l := len(v.Key); l > maxKeyLength {
			maxKeyLength = l
		}
	}
	connector := "├"
	rowConnector := "│"
	if final {
		connector = "└"
		rowConnector = " "
	}
	padding := 2 + indentation
	if b.Name != "" {
		legacyWriteLine(out, fmt.Sprintf("%s  %s", styles.Frame.PaddingLeft(indentation).Render(connector), styles.Warm.Bold(true).Render(b.Name)))
	}
	rows := []string{}
	for _, value := range b.Values {
		valueLines := legacyFormatStyledValueLines(styles, value.Value, legacyBlockValueWidth(out, maxKeyLength, padding, indentation))
		for i, line := range valueLines {
			key := strings.Repeat(" ", maxKeyLength+padding)
			if i == 0 {
				key = styles.Key.Width(maxKeyLength + padding).Render(value.Key)
			}
			rows = append(rows, fmt.Sprintf("%s  %s %s", styles.Frame.PaddingLeft(indentation).Render(rowConnector), key, line))
		}
	}
	if len(rows) != 0 {
		legacyWriteLine(out, strings.Join(rows, "\n"))
	}
}

func legacyBlockValueWidth(out *os.File, maxKeyLength int, padding int, indentation int) int {
	width, _, err := term.GetSize(out.Fd())
	if err != nil || width <= 0 {
		width = 100
	}
	prefixWidth := indentation + 1 + 2 + maxKeyLength + padding + 1
	return max(24, width-prefixWidth)
}

func legacyFormatStyledValueLines(styles Styles, value any, width int) []string {
	text, style := legacyStyledValue(styles, value)
	lines := legacyWrapText(text, width)
	for i, line := range lines {
		lines[i] = style.Render(line)
	}
	return lines
}

func legacyStyledValue(styles Styles, value any) (string, lipgloss.Style) {
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return "None", styles.Empty
		}
		return v, styles.Value
	case []string:
		if len(v) == 0 {
			return "None", styles.Empty
		}
		return strings.Join(v, ", "), styles.Secondary
	case bool:
		if v {
			return "true", styles.Success
		}
		return "false", styles.Muted
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(value), styles.Num
	case nil:
		return "None", styles.Empty
	default:
		return fmt.Sprint(value), styles.Value
	}
}

func legacyWrapText(value string, width int) []string {
	if width <= 0 || lipgloss.Width(value) <= width {
		return []string{value}
	}
	words := strings.Fields(value)
	if len(words) == 0 {
		return []string{value}
	}
	lines := []string{}
	line := ""
	for _, word := range words {
		if lipgloss.Width(word) > width {
			if line != "" {
				lines = append(lines, line)
				line = ""
			}
			lines = append(lines, legacySplitLongWord(word, width)...)
			continue
		}
		if line == "" {
			line = word
			continue
		}
		candidate := line + " " + word
		if lipgloss.Width(candidate) <= width {
			line = candidate
			continue
		}
		lines = append(lines, line)
		line = word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func legacySplitLongWord(word string, width int) []string {
	lines := []string{}
	var line strings.Builder
	lineWidth := 0
	for _, r := range word {
		next := string(r)
		nextWidth := lipgloss.Width(next)
		if lineWidth+nextWidth > width && line.Len() > 0 {
			lines = append(lines, line.String())
			line.Reset()
			lineWidth = 0
		}
		line.WriteRune(r)
		lineWidth += nextWidth
	}
	if line.Len() > 0 {
		lines = append(lines, line.String())
	}
	return lines
}

func legacyPadRight(value string, width int) string {
	gap := width - lipgloss.Width(value)
	if gap <= 0 {
		return value
	}
	return value + strings.Repeat(" ", gap)
}

func legacyPadLeft(value string, width int) string {
	gap := width - lipgloss.Width(value)
	if gap <= 0 {
		return value
	}
	return strings.Repeat(" ", gap) + value
}

func legacyIP(ip synthient.IPInfo, out *os.File, styles Styles, spacing bool) {
	network, location, intelligence := orZero(ip.Network), orZero(ip.Location), orZero(ip.Intelligence)
	legacyHeader(out, styles, "IP", ip.IP.String())
	legacyDivider(out, styles)
	blocks := []Block{
		{Name: "Network", Values: []BlockValue{
			{Key: "ASN", Value: network.ASN},
			{Key: "ISP", Value: network.ISP},
			{Key: "Type", Value: string(network.Type)},
			{Key: "Org", Value: network.Org},
			{Key: "Domain", Value: network.Domain},
			{Key: "Abuse Email", Value: network.AbuseEmail},
			{Key: "Abuse Phone", Value: network.AbusePhone},
		}},
		{Name: "Location", Values: []BlockValue{
			{Key: "City", Value: location.City},
			{Key: "State", Value: location.State},
			{Key: "Country", Value: location.Country},
			{Key: "Timezone", Value: location.Timezone},
			{Key: "Longitude", Value: location.Longitude},
			{Key: "Latitude", Value: location.Latitude},
			{Key: "Geo Hash", Value: location.GeoHash},
		}},
		{Name: "Intelligence", Values: []BlockValue{
			{Key: "Risk Score", Value: intelligence.RiskScore},
			{Key: "Behavior", Value: intelligence.Behavior},
			{Key: "Categories", Value: intelligence.Categories},
		}},
	}
	if len(intelligence.Devices) != 0 {
		devices := Block{Name: "Devices"}
		for _, device := range intelligence.Devices {
			label := string(device.OS)
			if device.Version != "" {
				label = fmt.Sprintf("%s %s", label, device.Version)
			}
			devices.Values = append(devices.Values, BlockValue{Key: label, Value: "Observed"})
		}
		blocks = append(blocks, devices)
	}
	if len(intelligence.Providers) != 0 {
		providers := Block{Name: "Proxy Providers"}
		for _, provider := range intelligence.Providers {
			value := provider.Type
			if provider.LastSeen > 0 {
				value = fmt.Sprintf("%s, last seen %s", value, provider.LastSeen.Time().Format(time.RFC3339))
			}
			providers.Values = append(providers.Values, BlockValue{Key: provider.Name, Value: value})
		}
		blocks = append(blocks, providers)
	}
	for i, block := range blocks {
		legacyBlockOutput(block, out, styles, 0, i+1 == len(blocks))
		if spacing && i+1 != len(blocks) {
			legacyDivider(out, styles)
		}
	}
}

func legacyDomain(domain synthient.DomainInfo, out *os.File, styles Styles) {
	legacyHeader(out, styles, "Domain", domain.Domain)
	legacyDivider(out, styles)
	blocks := []Block{
		{Name: "Status", Values: []BlockValue{
			{Key: "State", Value: string(domain.Status)},
			{Key: "Events 24h", Value: domain.Stats.Events24h},
			{Key: "Events 30d", Value: domain.Stats.TotalEvents30d},
			{Key: "Unique IPs 24h", Value: domain.UniqueIPs.Value24h},
			{Key: "Unique IPs 30d", Value: domain.UniqueIPs.Value30d},
		}},
		{Name: "Activity", Values: []BlockValue{
			{Key: "Peak Hour", Value: domain.ActivityStats.PeakHour},
			{Key: "Quiet Hour", Value: domain.ActivityStats.QuietHour},
			{Key: "Median Per Hour", Value: domain.ActivityStats.MedianPerHour},
			{Key: "P95 Per Hour", Value: domain.ActivityStats.P95PerHour},
			{Key: "Cadence", Value: string(domain.ActivityStats.Cadence)},
		}},
	}
	if domain.TopASN.ASN != 0 || domain.TopASN.Events != 0 {
		blocks = append(blocks, Block{Name: "Top ASN", Values: []BlockValue{
			{Key: "ASN", Value: domain.TopASN.ASN},
			{Key: "Events", Value: domain.TopASN.Events},
		}})
	}
	if len(domain.TopSubdomains) != 0 {
		block := Block{Name: "Top Subdomains"}
		for _, item := range domain.TopSubdomains {
			block.Values = append(block.Values, BlockValue{Key: item.Subdomain, Value: item.Count})
		}
		blocks = append(blocks, block)
	}
	if len(domain.TopPorts) != 0 {
		block := Block{Name: "Top Ports"}
		for _, item := range domain.TopPorts {
			block.Values = append(block.Values, BlockValue{Key: fmt.Sprint(item.Port), Value: item.Count})
		}
		blocks = append(blocks, block)
	}
	if len(domain.GeoDistribution) != 0 {
		block := Block{Name: "Geo Distribution"}
		for _, item := range domain.GeoDistribution {
			block.Values = append(block.Values, BlockValue{Key: item.CountryCode, Value: fmt.Sprintf("%d events, %d unique IPs", item.Events, item.UniqueIPs)})
		}
		blocks = append(blocks, block)
	}
	if len(domain.RecentEvents) != 0 {
		block := Block{Name: "Recent Events"}
		for _, item := range domain.RecentEvents {
			label := item.Timestamp.Time().Format(time.RFC3339)
			block.Values = append(block.Values, BlockValue{Key: label, Value: fmt.Sprintf("%s %s:%d %s", item.SourceIP, item.TargetSubdomain, item.Port, item.CountryCode)})
		}
		blocks = append(blocks, block)
	}
	for i, block := range blocks {
		legacyBlockOutput(block, out, styles, 0, i+1 == len(blocks))
		if i+1 != len(blocks) {
			legacyDivider(out, styles)
		}
	}
}

func legacyIpCSV(ip synthient.IPInfo, writer *csv.Writer) {
	network, location, intelligence := orZero(ip.Network), orZero(ip.Location), orZero(ip.Intelligence)
	providersData, err := json.Marshal(intelligence.Providers)
	if err != nil {
		panic(err)
	}
	devicesData, err := json.Marshal(intelligence.Devices)
	if err != nil {
		panic(err)
	}
	err = writer.Write([]string{
		ip.IP.String(),
		strconv.FormatInt(network.ASN, 10),
		network.ISP,
		string(network.Type),
		network.Org,
		network.Domain,
		network.AbuseEmail,
		network.AbusePhone,
		location.City,
		location.State,
		location.Country,
		location.Timezone,
		strconv.FormatFloat(location.Longitude, 'f', -1, 64),
		strconv.FormatFloat(location.Latitude, 'f', -1, 64),
		location.GeoHash,
		strings.Join(intelligence.Behavior, "|"),
		strings.Join(intelligence.Categories, "|"),
		strconv.Itoa(intelligence.RiskScore),
		string(devicesData),
		string(providersData),
	})
	if err != nil {
		panic(err)
	}
	writer.Flush()
}

// Fixtures.

func fullIP() synthient.IPInfo {
	return synthient.IPInfo{
		IP: netip.MustParseAddr("203.0.113.7"),
		Network: &synthient.Network{
			ASN:        64512,
			ISP:        "Example Networks",
			Org:        "Example Org",
			Domain:     "example.net",
			Type:       synthient.NetworkTypeResidential,
			AbuseEmail: "abuse@example.net",
			AbusePhone: "+1-555-0100",
		},
		Location: &synthient.Location{
			Country:   "US",
			State:     "California",
			City:      "San Francisco",
			Timezone:  "America/Los_Angeles",
			Latitude:  37.7749,
			Longitude: -122.4194,
			GeoHash:   "9q8yy",
		},
		Intelligence: &synthient.Intelligence{
			RiskScore:  87,
			Categories: []string{"RESIDENTIAL_PROXY", "VPN"},
			Behavior:   []string{"SCANNING", "CREDENTIAL_STUFFING"},
			Providers: []synthient.Provider{
				{Name: "BRIGHTDATA", Type: "RESIDENTIAL_PROXY", LastSeen: 1700000000},
				{Name: "NOSEEN", Type: "VPN"},
			},
			Devices: []synthient.Device{
				{OS: synthient.OSWindows, Version: "11"},
				{OS: synthient.OSLinux},
			},
		},
	}
}

// edgeIPs covers nil sections, empty and whitespace values, long values that
// wrap, words too long for a line, unicode, tabs, newlines and escapes.
func edgeIPs() []synthient.IPInfo {
	long := strings.Repeat("Very Long Internet Service Provider Name ", 6)
	longWord := strings.Repeat("abcdefghij", 25)
	return []synthient.IPInfo{
		fullIP(),
		{IP: netip.MustParseAddr("2001:db8::1")},
		{
			IP:           netip.MustParseAddr("198.51.100.1"),
			Network:      &synthient.Network{ISP: long, Org: "   ", Domain: longWord, AbuseEmail: "a " + longWord + " b"},
			Location:     &synthient.Location{City: "São Paulo", State: "東京都 " + strings.Repeat("東京都東京都 ", 20), Country: "BR", Latitude: math.Inf(1), Longitude: math.NaN()},
			Intelligence: &synthient.Intelligence{Categories: []string{}, Behavior: []string{long, "x"}},
		},
		{
			IP:       netip.MustParseAddr("198.51.100.2"),
			Network:  &synthient.Network{ISP: "tab\tseparated\tvalue", Org: "multi\nline\norg", Domain: "emoji 👍🏽 " + strings.Repeat("🎉", 60), AbuseEmail: "e\u0301 cafe\u0301 " + strings.Repeat("\u0301x ", 50)},
			Location: &synthient.Location{City: "bad \xff utf8 " + strings.Repeat("\xfe", 90), State: "\u0d4e prepend " + strings.Repeat("\u0d4e ", 60), Timezone: "skin \U0001F3FB " + strings.Repeat("\U0001F3FB ", 60)},
			Intelligence: &synthient.Intelligence{
				RiskScore:  -1,
				Categories: []string{"\u00a0nbsp", "zw\u200dj"},
				Providers:  []synthient.Provider{{Name: "名前", Type: "VPN"}, {Name: "Tab\tName", Type: ""}, {Name: "", Type: " "}},
				Devices:    []synthient.Device{{OS: "Mac OS X", Version: "14.1"}, {OS: ""}},
			},
		},
		{
			IP:           netip.MustParseAddr("198.51.100.3"),
			Network:      &synthient.Network{ISP: "red \x1b[31mtext\x1b[0m done", Org: "unterminated \x1b]8;;http://x", Domain: "del\x7fchar", AbuseEmail: "c1 \u009b31m"},
			Intelligence: &synthient.Intelligence{Providers: []synthient.Provider{{Name: "\x1b[1mBOLD", Type: "x"}}},
		},
	}
}

func fullDomain() synthient.DomainInfo {
	return synthient.DomainInfo{
		Domain:    "example.com",
		Status:    synthient.DomainStatusActive,
		Stats:     synthient.DomainStats{Events24h: 1234, TotalEvents30d: 98765},
		UniqueIPs: synthient.UniqueIPs{Value24h: 321, Value30d: 4321},
		TopASN:    synthient.ASNCount{ASN: 13335, Events: 777},
		TopSubdomains: []synthient.SubdomainCount{
			{Subdomain: "www", Count: 500},
			{Subdomain: "api.internal.example.com", Count: 12},
		},
		TopPorts:        []synthient.PortCount{{Port: 443, Count: 900}, {Port: 8080, Count: 3}},
		GeoDistribution: []synthient.CountryCount{{CountryCode: "US", Events: 10, UniqueIPs: 4}, {CountryCode: "DE", Events: 2, UniqueIPs: 1}},
		ActivityStats: synthient.ActivityStats{
			Cadence:       synthient.CadenceBusinessHours,
			MedianPerHour: 4,
			P95PerHour:    19,
			PeakHour:      14,
			QuietHour:     3,
		},
		RecentEvents: []synthient.DomainEvent{
			{Timestamp: 1700000000, SourceIP: "192.0.2.10", TargetSubdomain: "www", CountryCode: "US", Port: 443},
			{Timestamp: 1700000100000, SourceIP: "2001:db8::2", TargetSubdomain: strings.Repeat("deep.", 30) + "example.com", CountryCode: "FR", Port: 80},
		},
	}
}

func edgeBlocks() []Block {
	return []Block{
		{},
		{Name: "Only Name"},
		{Values: []BlockValue{{Key: "No", Value: "Name"}}},
		{Name: "Types", Values: []BlockValue{
			{Key: "int", Value: -42},
			{Key: "int8", Value: int8(-8)},
			{Key: "int16", Value: int16(16)},
			{Key: "int32", Value: int32(-32)},
			{Key: "int64", Value: int64(math.MaxInt64)},
			{Key: "uint", Value: uint(7)},
			{Key: "uint8", Value: uint8(255)},
			{Key: "uint16", Value: uint16(65535)},
			{Key: "uint32", Value: uint32(math.MaxUint32)},
			{Key: "uint64", Value: uint64(math.MaxUint64)},
			{Key: "float32", Value: float32(0.1)},
			{Key: "float64", Value: 1e21},
			{Key: "tiny", Value: 1e-7},
			{Key: "neg zero", Value: math.Copysign(0, -1)},
			{Key: "nan", Value: math.NaN()},
			{Key: "inf", Value: math.Inf(-1)},
			{Key: "true", Value: true},
			{Key: "false", Value: false},
			{Key: "nil", Value: nil},
			{Key: "empty list", Value: []string{}},
			{Key: "list", Value: []string{"a", "b"}},
			{Key: "named", Value: synthient.NetworkTypeMobile},
			{Key: "struct", Value: struct{ A int }{3}},
			{Key: "ptr", Value: (*int)(nil)},
		}},
		{Name: "Keys", Values: []BlockValue{
			{Key: "", Value: "empty key"},
			{Key: " lead", Value: "x"},
			{Key: "trail ", Value: "x"},
			{Key: "dou  ble", Value: "x"},
			{Key: "ünïcödé", Value: "x"},
			{Key: "tab\tkey", Value: "x"},
			{Key: "new\nline", Value: "x"},
			{Key: "esc\x1b[31m", Value: "x"},
		}},
	}
}

// Helpers.

// colorEnvs sets up the environment for each color profile the output can be
// written with. Each returns the profile the setup should produce.
var colorEnvs = []struct {
	name    string
	env     map[string]string
	noColor bool
	want    colorprofile.Profile
}{
	{name: "notty", env: map[string]string{"TERM": "xterm-256color"}, want: colorprofile.NoTTY},
	{name: "nocolor-flag", env: map[string]string{"TERM": "xterm-256color", "CLICOLOR_FORCE": "1", "COLORTERM": "truecolor"}, noColor: true, want: colorprofile.NoTTY},
	{name: "truecolor", env: map[string]string{"TERM": "xterm-256color", "CLICOLOR_FORCE": "1", "COLORTERM": "truecolor"}, want: colorprofile.TrueColor},
	{name: "ansi256", env: map[string]string{"TERM": "xterm-256color", "CLICOLOR_FORCE": "1"}, want: colorprofile.ANSI256},
	{name: "ansi", env: map[string]string{"TERM": "xterm", "CLICOLOR_FORCE": "1"}, want: colorprofile.ANSI},
	{name: "ascii", env: map[string]string{"TERM": "xterm", "TTY_FORCE": "1", "NO_COLOR": "1"}, want: colorprofile.ASCII},
}

func setColorEnv(tb testing.TB, env map[string]string, noColor bool) {
	tb.Helper()
	for _, key := range []string{"TERM", "CLICOLOR", "CLICOLOR_FORCE", "COLORTERM", "NO_COLOR", "TTY_FORCE", "WT_SESSION", "GOOGLE_CLOUD_SHELL", "TMUX"} {
		tb.Setenv(key, env[key])
	}
	previous := options.NoColor
	options.NoColor = noColor
	resetProfileCache()
	tb.Cleanup(func() {
		options.NoColor = previous
		resetProfileCache()
	})
}

// capture returns what fn writes to a file.
func capture(tb testing.TB, fn func(out *os.File)) string {
	tb.Helper()
	out, err := os.Create(filepath.Join(tb.TempDir(), "out"))
	if err != nil {
		tb.Fatal(err)
	}
	defer out.Close()
	fn(out)
	data, err := os.ReadFile(out.Name())
	if err != nil {
		tb.Fatal(err)
	}
	return string(data)
}

// styleSets returns the default styles for out and variants whose styles
// cannot take the fast rendering paths.
func styleSets(out *os.File) map[string]Styles {
	base := NewStyles(out)
	custom := base
	custom.Key = custom.Key.Background(lipgloss.Color("#202020")).PaddingRight(1)
	custom.Frame = custom.Frame.PaddingLeft(1)
	custom.Value = custom.Value.Underline(true)
	custom.Num = custom.Num.Width(6)
	custom.Empty = custom.Empty.Transform(strings.ToUpper)
	custom.Secondary = custom.Secondary.Strikethrough(true)
	custom.Warm = custom.Warm.Hyperlink("https://example.com")
	custom.Accent = custom.Accent.Reverse(true).PaddingLeft(2)
	custom.Title = custom.Title.SetString("pre")
	custom.Success = custom.Success.MaxWidth(3)
	custom.Muted = custom.Muted.UnderlineSpaces(true)

	plain := Styles{}
	return map[string]Styles{"default": base, "custom": custom, "zero": plain}
}

func assertSame(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: output differs from legacy rendering\n got: %q\nwant: %q", name, got, want)
	}
}

// Equivalence tests.

func TestRenderingMatchesLegacy(t *testing.T) {
	for _, ce := range colorEnvs {
		t.Run(ce.name, func(t *testing.T) {
			setColorEnv(t, ce.env, ce.noColor)
			probe, err := os.Create(filepath.Join(t.TempDir(), "probe"))
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			if got := profileFor(probe); got != ce.want {
				t.Fatalf("profile = %v, want %v", got, ce.want)
			}

			for styleName, styles := range styleSets(probe) {
				for i, ip := range edgeIPs() {
					for _, spacing := range []bool{true, false} {
						name := fmt.Sprintf("%s/ip%d/spacing=%v", styleName, i, spacing)
						got := capture(t, func(out *os.File) { IP(ip, out, styles, spacing) })
						want := capture(t, func(out *os.File) { legacyIP(ip, out, styles, spacing) })
						assertSame(t, name, got, want)
					}
				}

				for i, domain := range []synthient.DomainInfo{fullDomain(), {}} {
					got := capture(t, func(out *os.File) { Domain(domain, out, styles) })
					want := capture(t, func(out *os.File) { legacyDomain(domain, out, styles) })
					assertSame(t, fmt.Sprintf("%s/domain%d", styleName, i), got, want)
				}

				for i, block := range edgeBlocks() {
					for _, indentation := range []int{0, 1, 3} {
						for _, final := range []bool{true, false} {
							name := fmt.Sprintf("%s/block%d/indent=%d/final=%v", styleName, i, indentation, final)
							got := capture(t, func(out *os.File) { block.Output(out, styles, indentation, final) })
							want := capture(t, func(out *os.File) { legacyBlockOutput(block, out, styles, indentation, final) })
							assertSame(t, name, got, want)
						}
					}
				}

				ui := capture(t, func(out *os.File) {
					Header(out, styles, "Title")
					Header(out, styles, "Title", "detail", 42)
					Intro(out, styles, "Intro")
					Outro(out, styles, "Outro")
					Divider(out, styles)
					Info(out, styles, "Info")
					Done(out, styles, "Done")
					Warn(out, styles, "Warn\x1b[")
					Fail(out, styles, "Fail\nTwo")
					WriteLine(out)
					WriteLine(out, "a", 1, styles.Key.Render("k"))
				})
				legacyUI := capture(t, func(out *os.File) {
					legacyHeader(out, styles, "Title")
					legacyHeader(out, styles, "Title", "detail", 42)
					legacyMarkLine(out, styles.Frame, "┌", styles.Title, "Intro")
					legacyWriteLine(out, styles.Frame.Render("│"))
					legacyMarkLine(out, styles.Frame, "└", styles.Value, "Outro")
					legacyDivider(out, styles)
					legacyMarkLine(out, styles.Secondary, "●", styles.Value, "Info")
					legacyMarkLine(out, styles.Success, "◇", styles.Value, "Done")
					legacyMarkLine(out, styles.Warning, "▲", styles.Value, "Warn\x1b[")
					legacyMarkLine(out, styles.Error, "■", styles.Value, "Fail\nTwo")
					legacyWriteLine(out)
					legacyWriteLine(out, "a", 1, styles.Key.Render("k"))
				})
				assertSame(t, styleName+"/ui", ui, legacyUI)
			}
		})
	}
}

// TestUnterminatedEscapeIsStrippedPerLine checks that an unterminated escape
// sequence in one value cannot hide the lines after it when stripping.
func TestUnterminatedEscapeIsStrippedPerLine(t *testing.T) {
	setColorEnv(t, map[string]string{"TERM": "xterm"}, true)
	block := Block{Name: "B", Values: []BlockValue{{Key: "k", Value: "open \x1b]8;;"}}}
	render := func(fn func(out *os.File, styles Styles)) string {
		return capture(t, func(out *os.File) {
			styles := NewStyles(out)
			fn(out, styles)
		})
	}
	got := render(func(out *os.File, styles Styles) {
		block.Output(out, styles, 0, false)
		Divider(out, styles)
	})
	want := render(func(out *os.File, styles Styles) {
		legacyBlockOutput(block, out, styles, 0, false)
		legacyDivider(out, styles)
	})
	assertSame(t, "block", got, want)
	if !strings.HasSuffix(got, "│\n") {
		t.Errorf("divider after unterminated escape was lost: %q", got)
	}
}

// TestConcurrentRendering renders with different styles from many goroutines
// at once, so the race detector checks the shared caches and pooled
// renderers, and every result must still match the legacy rendering.
func TestConcurrentRendering(t *testing.T) {
	setColorEnv(t, colorEnvs[2].env, false)
	dir := t.TempDir()
	probe, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	sets := styleSets(probe)
	ips := edgeIPs()

	want := map[string]string{}
	for name, styles := range sets {
		want[name] = capture(t, func(out *os.File) {
			for _, ip := range ips {
				legacyIP(ip, out, styles, true)
			}
		})
	}

	errs := make(chan error, 24)
	for g := range cap(errs) {
		go func() {
			name := []string{"default", "custom", "zero"}[g%3]
			styles := sets[name]
			out, err := os.Create(filepath.Join(dir, fmt.Sprintf("out%d", g)))
			if err != nil {
				errs <- err
				return
			}
			defer out.Close()
			for range 5 {
				if _, err := out.Seek(0, 0); err != nil {
					errs <- err
					return
				}
				if err := out.Truncate(0); err != nil {
					errs <- err
					return
				}
				for _, ip := range ips {
					IP(ip, out, styles, true)
				}
			}
			got, err := os.ReadFile(out.Name())
			if err != nil {
				errs <- err
				return
			}
			if string(got) != want[name] {
				errs <- fmt.Errorf("goroutine %d (%s styles): output differs from legacy rendering", g, name)
				return
			}
			errs <- nil
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// Golden tests.

func TestIPGoldenNoColor(t *testing.T) {
	setColorEnv(t, nil, true)
	got := capture(t, func(out *os.File) { IP(fullIP(), out, NewStyles(out), true) })
	want := `◆  IP 203.0.113.7
│
├  Network
│  ASN           64512
│  ISP           Example Networks
│  Type          RESIDENTIAL
│  Org           Example Org
│  Domain        example.net
│  Abuse Email   abuse@example.net
│  Abuse Phone   +1-555-0100
│
├  Location
│  City        San Francisco
│  State       California
│  Country     US
│  Timezone    America/Los_Angeles
│  Longitude   -122.4194
│  Latitude    37.7749
│  Geo Hash    9q8yy
│
├  Intelligence
│  Risk Score   87
│  Behavior     SCANNING, CREDENTIAL_STUFFING
│  Categories   RESIDENTIAL_PROXY, VPN
│
├  Devices
│  Windows 11   Observed
│  Linux        Observed
│
└  Proxy Providers
   BRIGHTDATA   RESIDENTIAL_PROXY, last seen 2023-11-14T22:13:20Z
   NOSEEN       VPN
`
	if got != want {
		t.Errorf("IP output mismatch\n got:\n%s\nwant:\n%s", got, want)
	}

	got = capture(t, func(out *os.File) {
		IP(synthient.IPInfo{IP: netip.MustParseAddr("2001:db8::1")}, out, NewStyles(out), false)
	})
	want = `◆  IP 2001:db8::1
│
├  Network
│  ASN           0
│  ISP           None
│  Type          None
│  Org           None
│  Domain        None
│  Abuse Email   None
│  Abuse Phone   None
├  Location
│  City        None
│  State       None
│  Country     None
│  Timezone    None
│  Longitude   0
│  Latitude    0
│  Geo Hash    None
└  Intelligence
   Risk Score   0
   Behavior     None
   Categories   None
`
	if got != want {
		t.Errorf("nil IP output mismatch\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestDomainGoldenNoColor(t *testing.T) {
	setColorEnv(t, nil, true)
	domain := fullDomain()
	domain.RecentEvents = domain.RecentEvents[:1]
	got := capture(t, func(out *os.File) { Domain(domain, out, NewStyles(out)) })
	want := `◆  Domain example.com
│
├  Status
│  State            active
│  Events 24h       1234
│  Events 30d       98765
│  Unique IPs 24h   321
│  Unique IPs 30d   4321
│
├  Activity
│  Peak Hour         14
│  Quiet Hour        3
│  Median Per Hour   4
│  P95 Per Hour      19
│  Cadence           Activity follows a weekday business-hours pattern.
│
├  Top ASN
│  ASN      13335
│  Events   777
│
├  Top Subdomains
│  www                        500
│  api.internal.example.com   12
│
├  Top Ports
│  443    900
│  8080   3
│
├  Geo Distribution
│  US   10 events, 4 unique IPs
│  DE   2 events, 1 unique IPs
│
└  Recent Events
   2023-11-14T22:13:20Z   192.0.2.10 www:443 US
`
	if got != want {
		t.Errorf("Domain output mismatch\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestBlockGoldenWrapping(t *testing.T) {
	setColorEnv(t, nil, true)
	block := Block{Name: "Wrap", Values: []BlockValue{
		{Key: "Words", Value: strings.Repeat("lorem ipsum ", 12)},
		{Key: "Long", Value: strings.Repeat("0123456789", 10)},
		{Key: "Unicode", Value: strings.Repeat("東京 ", 30)},
	}}
	got := capture(t, func(out *os.File) { block.Output(out, NewStyles(out), 0, true) })
	want := `└  Wrap
   Words     lorem ipsum lorem ipsum lorem ipsum lorem ipsum lorem ipsum lorem ipsum lorem ipsum
             lorem ipsum lorem ipsum lorem ipsum lorem ipsum lorem ipsum
   Long      012345678901234567890123456789012345678901234567890123456789012345678901234567890123456
             7890123456789
   Unicode   東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京
             東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京 東京
`
	if got != want {
		t.Errorf("Block output mismatch\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestColorOutputIsStyled(t *testing.T) {
	setColorEnv(t, colorEnvs[2].env, false)
	got := capture(t, func(out *os.File) { IP(fullIP(), out, NewStyles(out), true) })
	if !strings.Contains(got, "\x1b[38;2;") {
		t.Fatalf("truecolor output has no truecolor sequences: %q", got)
	}
	if stripped := ansi.Strip(got); !strings.Contains(stripped, "│  ASN           64512\n") {
		t.Errorf("stripped truecolor output lost its layout: %q", stripped)
	}
}

// Unit tests against the legacy helpers.

func TestWrapTextMatchesLegacy(t *testing.T) {
	cases := []struct {
		value string
		width int
		want  []string
	}{
		{"short", 10, []string{"short"}},
		{"", 10, []string{""}},
		{"   ", 2, []string{"   "}},
		{"hello world foo", 11, []string{"hello world", "foo"}},
		{"hello  world\tfoo\nbar", 5, []string{"hello", "world", "foo", "bar"}},
		{"abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"ab abcdefghij cd", 4, []string{"ab", "abcd", "efgh", "ij", "cd"}},
		{"東京 東京 東京", 9, []string{"東京 東京", "東京"}},
		{"東京東京東京", 5, []string{"東京", "東京", "東京"}},
		{"anything", 0, []string{"anything"}},
		{"anything", -1, []string{"anything"}},
	}
	for _, tc := range cases {
		got := wrapText(tc.value, tc.width)
		if !equalLines(got, tc.want) {
			t.Errorf("wrapText(%q, %d) = %q, want %q", tc.value, tc.width, got, tc.want)
		}
		if legacy := legacyWrapText(tc.value, tc.width); !equalLines(got, legacy) {
			t.Errorf("wrapText(%q, %d) = %q, legacy %q", tc.value, tc.width, got, legacy)
		}
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		value := randomText(rng, rng.IntN(120))
		width := rng.IntN(30) - 1
		if got, want := wrapText(value, width), legacyWrapText(value, width); !equalLines(got, want) {
			t.Fatalf("wrapText(%q, %d) = %q, legacy %q", value, width, got, want)
		}
	}
}

func TestSplitLongWordMatchesLegacy(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 5000 {
		word := strings.Join(strings.Fields(randomText(rng, rng.IntN(60))), "")
		width := rng.IntN(10) + 1
		if got, want := splitLongWord(word, width), legacySplitLongWord(word, width); !equalLines(got, want) {
			t.Fatalf("splitLongWord(%q, %d) = %q, legacy %q", word, width, got, want)
		}
	}
}

func TestPadMatchesLegacy(t *testing.T) {
	styles := NewStyles(os.Stdout)
	cases := []struct {
		value       string
		width       int
		right, left string
	}{
		{"abc", 6, "abc   ", "   abc"},
		{"abc", 3, "abc", "abc"},
		{"abc", 1, "abc", "abc"},
		{"", 2, "  ", "  "},
		{"東京", 6, "東京  ", "  東京"},
		{"a\nbcd", 5, "a\nbcd  ", "  a\nbcd"},
	}
	for _, tc := range cases {
		if got := PadRight(tc.value, tc.width); got != tc.right {
			t.Errorf("PadRight(%q, %d) = %q, want %q", tc.value, tc.width, got, tc.right)
		}
		if got := PadLeft(tc.value, tc.width); got != tc.left {
			t.Errorf("PadLeft(%q, %d) = %q, want %q", tc.value, tc.width, got, tc.left)
		}
	}

	values := []string{
		styles.Key.Render("scope"),
		"\x1b[38;2;1;2;3mrgb\x1b[m",
		"\x1b[1;38:5:4mcolon\x1b[0m",
		"\x1b[31",
		"\x1b]8;;http://x\x07link\x1b]8;;\x07",
		"\x1b[?25lcursor",
		"\x01ctl",
		"del\x7f",
		"\xff",
	}
	rng := rand.New(rand.NewPCG(5, 6))
	for range 2000 {
		values = append(values, randomText(rng, rng.IntN(30)))
	}
	for _, value := range values {
		for _, width := range []int{0, 3, 10, 40} {
			if got, want := PadRight(value, width), legacyPadRight(value, width); got != want {
				t.Fatalf("PadRight(%q, %d) = %q, legacy %q", value, width, got, want)
			}
			if got, want := PadLeft(value, width), legacyPadLeft(value, width); got != want {
				t.Fatalf("PadLeft(%q, %d) = %q, legacy %q", value, width, got, want)
			}
		}
	}
}

func TestStyledValueMatchesFmt(t *testing.T) {
	styles := NewStyles(os.Stdout)
	values := []any{
		0, -1, math.MaxInt, math.MinInt,
		int8(math.MinInt8), int16(math.MaxInt16), int32(math.MinInt32), int64(math.MinInt64),
		uint(math.MaxUint), uint8(1), uint16(2), uint32(3), uint64(math.MaxUint64),
		float32(0), float32(1.5), float32(3.4e38), float32(1e-45), float32(math.Inf(1)), float32(math.NaN()),
		0.0, 1.0, -2.5, 0.1, 1e6, 1e20, 1e21, 123456789.0, 1e-4, 1e-5, 37.7749, -122.4194,
		math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), math.NaN(), math.Copysign(0, -1),
		"", " ", "text", []string{}, []string(nil), []string{"a"}, true, false, nil,
		synthient.OSLinux, synthient.Timestamp(5), struct{}{}, []int{1},
	}
	for _, value := range values {
		text, id := styledValue(value)
		wantText, wantStyle := legacyStyledValue(styles, value)
		if text != wantText {
			t.Errorf("styledValue(%#v) text = %q, want %q", value, text, wantText)
		}
		if got, want := styles.byID(id).Render("x"), wantStyle.Render("x"); got != want {
			t.Errorf("styledValue(%#v) style renders %q, want %q", value, got, want)
		}
	}
}

func TestIpCSVMatchesLegacy(t *testing.T) {
	ips := append(edgeIPs(), synthient.IPInfo{
		IP:           netip.MustParseAddr("192.0.2.1"),
		Intelligence: &synthient.Intelligence{Providers: []synthient.Provider{}, Devices: []synthient.Device{}},
	})
	var got, want bytes.Buffer
	gotWriter, wantWriter := csv.NewWriter(&got), csv.NewWriter(&want)
	for _, ip := range ips {
		IpCSV(ip, gotWriter)
		legacyIpCSV(ip, wantWriter)
		if got.String() != want.String() {
			t.Fatalf("IpCSV(%s) mismatch\n got: %q\nwant: %q", ip.IP, got.String(), want.String())
		}
	}

	var row bytes.Buffer
	IpCSV(fullIP(), csv.NewWriter(&row))
	wantRow := `203.0.113.7,64512,Example Networks,RESIDENTIAL,Example Org,example.net,abuse@example.net,+1-555-0100,San Francisco,California,US,America/Los_Angeles,-122.4194,37.7749,9q8yy,SCANNING|CREDENTIAL_STUFFING,RESIDENTIAL_PROXY|VPN,87,"[{""os"":""Windows"",""version"":""11"",""last_seen"":0},{""os"":""Linux"",""version"":"""",""last_seen"":0}]","[{""provider"":""BRIGHTDATA"",""type"":""RESIDENTIAL_PROXY"",""last_seen"":1700000000},{""provider"":""NOSEEN"",""type"":""VPN"",""last_seen"":0}]"` + "\n"
	if row.String() != wantRow {
		t.Errorf("IpCSV row = %q, want %q", row.String(), wantRow)
	}

	row.Reset()
	IpCSV(synthient.IPInfo{IP: netip.MustParseAddr("192.0.2.2")}, csv.NewWriter(&row))
	if want := "192.0.2.2,0,,,,,,,,,,,0,0,,,,0,null,null\n"; row.String() != want {
		t.Errorf("IpCSV nil row = %q, want %q", row.String(), want)
	}
}

func TestNeedsStrip(t *testing.T) {
	for b := range 0x80 {
		s := string(rune(b))
		if isStripClean(s) != !needsStripBytes([]byte(s)) {
			t.Errorf("isStripClean(%q) disagrees with needsStripBytes", s)
		}
		if isStripClean(s) && ansi.Strip(s) != s {
			t.Errorf("isStripClean(%q) = true, but ansi.Strip changes it to %q", s, ansi.Strip(s))
		}
	}
	rng := rand.New(rand.NewPCG(7, 8))
	for range 20000 {
		s := randomText(rng, rng.IntN(40))
		if isStripClean(s) != !needsStripBytes([]byte(s)) {
			t.Fatalf("isStripClean(%q) disagrees with needsStripBytes", s)
		}
		if isStripClean(s) && ansi.Strip(s) != s {
			t.Fatalf("isStripClean(%q) = true, but ansi.Strip changes it to %q", s, ansi.Strip(s))
		}
	}
}

func TestSimpleWidthMatchesLipgloss(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 10))
	values := []string{"", "abc", "\x1b[31mred\x1b[m", "\x1b[38;2;1;2;3;1mx", "\x1b[m", "\x1b[", "\x1b[31", "a\nb"}
	for range 20000 {
		values = append(values, randomText(rng, rng.IntN(30)))
	}
	for _, value := range values {
		if w, ok := simpleWidth(value); ok && w != lipgloss.Width(value) {
			t.Fatalf("simpleWidth(%q) = %d, lipgloss.Width = %d", value, w, lipgloss.Width(value))
		}
		if got, want := textWidth(value), lipgloss.Width(value); got != want {
			t.Fatalf("textWidth(%q) = %d, want %d", value, got, want)
		}
	}
}

// TestProfileForRespectsNoColor checks that the cached profile never hides a
// change to options.NoColor.
func TestProfileForRespectsNoColor(t *testing.T) {
	setColorEnv(t, colorEnvs[2].env, false)
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if got := profileFor(out); got != colorprofile.TrueColor {
		t.Fatalf("profile = %v, want TrueColor", got)
	}
	options.NoColor = true
	if got := profileFor(out); got != colorprofile.NoTTY {
		t.Fatalf("profile with NoColor = %v, want NoTTY", got)
	}
	options.NoColor = false
	if got := profileFor(out); got != colorprofile.TrueColor {
		t.Fatalf("profile after NoColor = %v, want TrueColor", got)
	}
}

func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// textPieces mixes ASCII, whitespace, wide and combining characters,
// grapheme extenders, control characters, escapes and invalid UTF-8.
var textPieces = []string{
	"a", "b", "Z", "1", ".", "-", " ", " ", " ", "  ", "\t", "\n", "\r",
	"é", "ü", "東", "京", "👍", "🏽", "🎉", "\u0301", "\u200d", "\u00a0", "\u0e33",
	"\u0d4e", "\uff9e", "\U0001F1FA", "\U0001F1F8", "\x1b[31m", "\x1b[m", "\x1b", "\x7f", "\x01", "\xff", "\u009b",
	"word", "longerword",
}

func randomText(rng *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		b.WriteString(textPieces[rng.IntN(len(textPieces))])
	}
	return b.String()
}

// Benchmarks. The Legacy variants run the previous implementation, so
// comparing them shows the speedup.

func benchIPs(n int) []synthient.IPInfo {
	ips := make([]synthient.IPInfo, n)
	for i := range ips {
		ip := fullIP()
		ip.IP = netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		ips[i] = ip
	}
	return ips
}

func devNull(b *testing.B) *os.File {
	b.Helper()
	out, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { out.Close() })
	return out
}

func benchmarkIPText(b *testing.B, env map[string]string, write func(synthient.IPInfo, *os.File, Styles, bool)) {
	setColorEnv(b, env, false)
	out := devNull(b)
	styles := NewStyles(out)
	ips := benchIPs(1000)
	b.ReportAllocs()
	for b.Loop() {
		for i, ip := range ips {
			write(ip, out, styles, false)
			if i+1 != len(ips) {
				WriteLine(out)
			}
		}
	}
}

func BenchmarkIPText1000(b *testing.B) {
	benchmarkIPText(b, colorEnvs[0].env, IP)
}

func BenchmarkIPText1000Legacy(b *testing.B) {
	benchmarkIPText(b, colorEnvs[0].env, legacyIP)
}

func BenchmarkIPText1000TrueColor(b *testing.B) {
	benchmarkIPText(b, colorEnvs[2].env, IP)
}

func BenchmarkIPText1000TrueColorLegacy(b *testing.B) {
	benchmarkIPText(b, colorEnvs[2].env, legacyIP)
}

func benchmarkDomain(b *testing.B, write func(synthient.DomainInfo, *os.File, Styles)) {
	setColorEnv(b, colorEnvs[0].env, false)
	out := devNull(b)
	styles := NewStyles(out)
	domain := fullDomain()
	b.ReportAllocs()
	for b.Loop() {
		write(domain, out, styles)
	}
}

func BenchmarkDomain(b *testing.B)       { benchmarkDomain(b, Domain) }
func BenchmarkDomainLegacy(b *testing.B) { benchmarkDomain(b, legacyDomain) }

func benchmarkBlock(b *testing.B, write func(Block, *os.File, Styles)) {
	setColorEnv(b, colorEnvs[0].env, false)
	out := devNull(b)
	styles := NewStyles(out)
	block := Block{Name: "Network", Values: []BlockValue{
		{Key: "ASN", Value: int64(64512)},
		{Key: "ISP", Value: "Example Networks"},
		{Key: "Type", Value: "RESIDENTIAL"},
		{Key: "Org", Value: strings.Repeat("Example Org ", 20)},
		{Key: "Risk", Value: 87},
		{Key: "Behavior", Value: []string{"SCANNING", "CREDENTIAL_STUFFING"}},
		{Key: "Clean", Value: false},
	}}
	b.ReportAllocs()
	for b.Loop() {
		write(block, out, styles)
	}
}

func BenchmarkBlockOutput(b *testing.B) {
	benchmarkBlock(b, func(block Block, out *os.File, styles Styles) { block.Output(out, styles, 0, false) })
}

func BenchmarkBlockOutputLegacy(b *testing.B) {
	benchmarkBlock(b, func(block Block, out *os.File, styles Styles) { legacyBlockOutput(block, out, styles, 0, false) })
}

var wrapInput = strings.Repeat("lorem ipsum dolor sit amet consectetur ", 25)

func BenchmarkWrapText(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = wrapText(wrapInput, 80)
	}
}

func BenchmarkWrapTextLegacy(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = legacyWrapText(wrapInput, 80)
	}
}

func benchmarkIpCSV(b *testing.B, write func(synthient.IPInfo, *csv.Writer)) {
	ips := benchIPs(1000)
	for i := range ips {
		if i%2 == 0 {
			ips[i].Intelligence.Providers = nil
			ips[i].Intelligence.Devices = []synthient.Device{}
		}
	}
	writer := csv.NewWriter(devNull(b))
	b.ReportAllocs()
	for b.Loop() {
		for _, ip := range ips {
			write(ip, writer)
		}
	}
}

func BenchmarkIpCSV1000(b *testing.B)       { benchmarkIpCSV(b, IpCSV) }
func BenchmarkIpCSV1000Legacy(b *testing.B) { benchmarkIpCSV(b, legacyIpCSV) }
