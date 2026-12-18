package output

import (
	"encoding/csv"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/synthient/synthient-go"
	"go.mattglei.ch/timber"
)

func IP(ip synthient.IPInfo, out *os.File, styles Styles, spacing bool) {
	render(out, styles, func(r *renderer) { renderIP(r, ip, spacing) })
}

func renderIP(r *renderer, ip synthient.IPInfo, spacing bool) {
	network, location, intelligence := orZero(ip.Network), orZero(ip.Location), orZero(ip.Intelligence)
	r.header("IP", ip.IP.String())
	r.divider()

	blocks := 3
	if len(intelligence.Devices) != 0 {
		blocks++
	}
	if len(intelligence.Providers) != 0 {
		blocks++
	}
	rendered := 0
	block := func(name string, rows []row) {
		rendered++
		r.block(name, rows, 0, rendered == blocks)
		if spacing && rendered != blocks {
			r.divider()
		}
	}

	rows := append(r.rows[:0],
		intRow("ASN", network.ASN),
		stringRow("ISP", network.ISP),
		stringRow("Type", string(network.Type)),
		stringRow("Org", network.Org),
		stringRow("Domain", network.Domain),
		stringRow("Abuse Email", network.AbuseEmail),
		stringRow("Abuse Phone", network.AbusePhone),
	)
	block("Network", rows)

	rows = append(rows[:0],
		stringRow("City", location.City),
		stringRow("State", location.State),
		stringRow("Country", location.Country),
		stringRow("Timezone", location.Timezone),
		floatRow("Longitude", location.Longitude),
		floatRow("Latitude", location.Latitude),
		stringRow("Geo Hash", location.GeoHash),
	)
	block("Location", rows)

	rows = append(rows[:0],
		intRow("Risk Score", int64(intelligence.RiskScore)),
		listRow("Behavior", intelligence.Behavior),
		listRow("Categories", intelligence.Categories),
	)
	block("Intelligence", rows)

	if len(intelligence.Devices) != 0 {
		rows = rows[:0]
		for _, device := range intelligence.Devices {
			label := string(device.OS)
			if device.Version != "" {
				label = label + " " + device.Version
			}
			rows = append(rows, stringRow(label, "Observed"))
		}
		block("Devices", rows)
	}

	if len(intelligence.Providers) != 0 {
		rows = rows[:0]
		for _, provider := range intelligence.Providers {
			value := provider.Type
			if provider.LastSeen > 0 {
				value = value + ", last seen " + provider.LastSeen.Time().Format(time.RFC3339)
			}
			rows = append(rows, stringRow(provider.Name, value))
		}
		block("Proxy Providers", rows)
	}

	r.rows = rows[:0]
}

func IpCSV(ip synthient.IPInfo, writer *csv.Writer) {
	network, location, intelligence := orZero(ip.Network), orZero(ip.Location), orZero(ip.Intelligence)
	providersData := marshalList(intelligence.Providers, "providers")
	devicesData := marshalList(intelligence.Devices, "devices")

	row := [...]string{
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
		devicesData,
		providersData,
	}
	err := writer.Write(row[:])
	if err != nil {
		timber.Fatal(err, "failed to write csv row for ip")
	}
	// Callers rely on each row reaching the output without flushing.
	writer.Flush()
}

// marshalList returns the JSON encoding of list, skipping the encoder for nil
// and empty lists.
func marshalList[T any](list []T, name string) string {
	if list == nil {
		return "null"
	}
	if len(list) == 0 {
		return "[]"
	}
	data, err := json.Marshal(list)
	if err != nil {
		timber.Fatalf(err, "failed to marshal JSON data for %s data", name)
	}
	return string(data)
}

func orZero[T any](value *T) T {
	if value == nil {
		var zero T
		return zero
	}
	return *value
}
