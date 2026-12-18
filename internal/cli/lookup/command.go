package lookup

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"github.com/synthient/cli/internal/app"
	"github.com/synthient/cli/internal/cli/auth"
	"github.com/synthient/cli/internal/conf"
	"github.com/synthient/cli/internal/output"
	"github.com/synthient/cli/internal/utils"
	"github.com/synthient/synthient-go"
	"go.mattglei.ch/timber"
)

const (
	// batchSize is the most addresses synthient-go's LookupIPs accepts in one
	// request.
	batchSize = 1000
	// batchConcurrency caps how many batch requests run at once.
	batchConcurrency = 4
	// csvBufferSize is the write buffer for CSV output.
	csvBufferSize = 64 << 10
)

var ipCSVHeader = [...]string{
	"ip",
	"network.asn",
	"network.isp",
	"network.type",
	"network.org",
	"network.domain",
	"network.abuse_email",
	"network.abuse_phone",
	"location.city",
	"location.state",
	"location.country",
	"location.timezone",
	"location.longitude",
	"location.latitude",
	"location.geohash",
	"intelligence.behavior",
	"intelligence.categories",
	"intelligence.riskscore",
	"intelligence.devices",
	"intelligence.providers",
}

var Command = &cobra.Command{
	Use:   "lookup [ip ...]",
	Short: "Lookup information about a given IP",
	Long:  "Lookup IP intelligence. Multiple IPs use the documented batch endpoint, and stdin can provide additional whitespace-separated IPs.",
	Run: func(cmd *cobra.Command, args []string) {
		runIPs(args)
	},
}

var IPCommand = &cobra.Command{
	Use:   "ip [ip ...]",
	Short: "Lookup IP intelligence",
	Run: func(cmd *cobra.Command, args []string) {
		runIPs(args)
	},
}

func init() {
	Command.AddCommand(IPCommand)
}

func runIPs(args []string) {
	validateFormat()

	out, closeOut := output.Open(flags.output)
	defer closeOut()

	addrs, err := utils.ParseUniqueIPs(args, utils.PipedStdin())
	if err != nil {
		timber.FatalMsg(err.Error())
	}

	if len(addrs) == 0 {
		output.Warn(out, output.NewStyles(out), "Given zero IP addresses to lookup")
		return
	}

	config, err := conf.Read()
	if err != nil {
		app.Fatal(err, "failed to read from config file")
	}

	client, err := auth.SynthientClient(config)
	if err != nil {
		app.Fatal(err, "failed to create synthient client")
	}

	ips, err := lookupIPs(context.Background(), client, addrs)
	if err != nil {
		if len(addrs) == 1 {
			app.Fatal(err, "failed to lookup given IP")
		}
		app.Fatal(err, "failed to lookup given IPs")
	}

	switch flags.format {
	case "text":
		styles := output.NewStyles(out)
		for i, ip := range ips {
			output.IP(ip, out, styles, len(ips) == 1)
			if i+1 != len(ips) {
				output.WriteLine(out)
			}
		}
	case "json":
		output.JSON(out, ips)
	case "csv":
		buffered := bufio.NewWriterSize(out, csvBufferSize)
		writer := csv.NewWriter(buffered)
		err := writer.Write(ipCSVHeader[:])
		if err != nil {
			app.Fatal(err, "failed to write csv header")
		}
		var row [len(ipCSVHeader)]string
		for i := range ips {
			err = writeIPCSVRow(writer, &row, &ips[i])
			if err != nil {
				app.Fatal(err, "failed to write csv row for ip")
			}
		}
		writer.Flush()
		err = writer.Error()
		if err != nil {
			app.Fatal(err, "failed to write csv")
		}
		err = buffered.Flush()
		if err != nil {
			app.Fatal(err, "failed to write csv")
		}
	}
}

// lookupIPs looks up addrs, which should hold no duplicates. One address uses
// the single lookup endpoint and up to batchSize use one batch request. More
// are split into batches of batchSize that run at most batchConcurrency at a
// time; their results are returned in batch order, and the first failure
// cancels the batches still running.
func lookupIPs(ctx context.Context, client *synthient.Client, addrs []netip.Addr) ([]synthient.IPInfo, error) {
	switch {
	case len(addrs) == 0:
		return nil, nil
	case len(addrs) == 1:
		resp, err := client.LookupIP(ctx, addrs[0])
		if err != nil {
			return nil, err
		}
		return []synthient.IPInfo{*resp}, nil
	case len(addrs) <= batchSize:
		return client.LookupIPs(ctx, addrs)
	default:
		return lookupBatches(ctx, addrs, batchSize, batchConcurrency, client.LookupIPs)
	}
}

type batchLookup func(context.Context, []netip.Addr) ([]synthient.IPInfo, error)

func lookupBatches(
	ctx context.Context,
	addrs []netip.Addr,
	size, workers int,
	lookup batchLookup,
) ([]synthient.IPInfo, error) {
	batches := slices.Collect(slices.Chunk(addrs, size))
	results := make([][]synthient.IPInfo, len(batches))

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(batches)) {
		wg.Go(func() {
			for i := range next {
				if ctx.Err() != nil {
					continue
				}
				resp, err := lookup(ctx, batches[i])
				if err != nil {
					cancel(fmt.Errorf("batch %d of %d: %w", i+1, len(batches), err))
					continue
				}
				results[i] = resp
			}
		})
	}
feed:
	for i := range batches {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()

	err := context.Cause(ctx)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, result := range results {
		total += len(result)
	}
	ips := make([]synthient.IPInfo, 0, total)
	for _, result := range results {
		ips = append(ips, result...)
	}
	return ips, nil
}

// writeIPCSVRow writes ip as one CSV row with the same columns and formatting
// as output.IpCSV, reusing row for the fields and leaving flushing to the
// caller.
func writeIPCSVRow(writer *csv.Writer, row *[len(ipCSVHeader)]string, ip *synthient.IPInfo) error {
	var (
		network      synthient.Network
		location     synthient.Location
		intelligence synthient.Intelligence
	)
	if ip.Network != nil {
		network = *ip.Network
	}
	if ip.Location != nil {
		location = *ip.Location
	}
	if ip.Intelligence != nil {
		intelligence = *ip.Intelligence
	}
	devices, err := jsonList(intelligence.Devices)
	if err != nil {
		return fmt.Errorf("marshal devices: %w", err)
	}
	providers, err := jsonList(intelligence.Providers)
	if err != nil {
		return fmt.Errorf("marshal providers: %w", err)
	}

	row[0] = ip.IP.String()
	row[1] = strconv.FormatInt(network.ASN, 10)
	row[2] = network.ISP
	row[3] = string(network.Type)
	row[4] = network.Org
	row[5] = network.Domain
	row[6] = network.AbuseEmail
	row[7] = network.AbusePhone
	row[8] = location.City
	row[9] = location.State
	row[10] = location.Country
	row[11] = location.Timezone
	row[12] = strconv.FormatFloat(location.Longitude, 'f', -1, 64)
	row[13] = strconv.FormatFloat(location.Latitude, 'f', -1, 64)
	row[14] = location.GeoHash
	row[15] = strings.Join(intelligence.Behavior, "|")
	row[16] = strings.Join(intelligence.Categories, "|")
	row[17] = strconv.Itoa(intelligence.RiskScore)
	row[18] = devices
	row[19] = providers
	return writer.Write(row[:])
}

// jsonList encodes values as json.Marshal does, skipping the encoder for the
// nil and empty lists most addresses have.
func jsonList[T any](values []T) (string, error) {
	if values == nil {
		return "null", nil
	}
	if len(values) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func validateFormat() {
	if !slices.Contains(formats, flags.format) {
		timber.FatalMsgf("invalid output format %q; valid formats: %s", flags.format, strings.Join(formats, "|"))
	}
}
