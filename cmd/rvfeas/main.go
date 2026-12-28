// Command rvfeas answers the feasibility questions of issues
// Jasper-Ben/RainVector#2 and #47: can a pure-Go decoder read a real KNMI radar
// product correctly on a desktop machine, what does each forecast step actually
// cover, and can the same reader read the longer-range HARMONIE parameter files
// without a C toolchain?
//
// The verification never trusts the decoder's own output: `compare` checks it
// against a contract produced by h5py and PROJ, `intervals` checks the claimed
// period of every radar step against the separate accumulation product that
// states its own span, and `harmonie` checks a NetCDF-4 parameter file against
// the contract tools/knmi_harmonie/harmonie.py writes from h5py and PROJ.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/verify"
)

var cli struct {
	Fetch           fetchCmd           `cmd:"" help:"Download a KNMI Open Data file and report what it says about itself."`
	Decode          decodeCmd          `cmd:"" help:"Describe a KNMI file with the pure-Go decoder."`
	Compare         compareCmd         `cmd:"" help:"Compare the Go contract with the h5py+PROJ reference contract of the same file."`
	Intervals       intervalsCmd       `cmd:"" help:"State which period each forecast step covers, proved against accumulation products."`
	DomainMask      domainMaskCmd      `cmd:"" help:"Identify the companion accumulation or verify a forecast's domain mask."`
	MeasureRasters  measureRastersCmd  `cmd:"" help:"Measure decoding every precipitation raster on Linux or Android."`
	MeasureSnapshot measureSnapshotCmd `cmd:"" help:"Measure opening and sampling a published snapshot payload on Linux or Android."`
	MeasureEncoding measureEncodingCmd `cmd:"" help:"Measure what a normalized forecast snapshot costs on a real KNMI pair."`
	Harmonie        harmonieCmd        `cmd:"" help:"Read a KNMI HARMONIE Dutch-domain parameter file with the pure-Go reader."`
}

func main() {
	context := kong.Parse(&cli,
		kong.Name("rvfeas"),
		kong.Description("KNMI radar forecast feasibility checks."),
		kong.UsageOnError(),
	)
	if err := context.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "rvfeas:", err)
		os.Exit(1)
	}
}

type fetchCmd struct {
	File    string `help:"File name in the dataset, e.g. RAD_NL25_RAC_FM_202612200040.h5." required:""`
	Dataset string `help:"KNMI Open Data dataset." default:"radar_forecast" enum:"radar_forecast,nl_rdr_data_rtcor_5m,uwcw-ha-det-nl-s1"`
	Version string `help:"Dataset version." default:"2.0"`
	Out     string `help:"Directory to write the file into." default:"testdata/knmi" type:"path"`
	APIKey  string `help:"KNMI Open Data API key." env:"KNMI_OPEN_DATA_API_KEY"`
}

func (cmd *fetchCmd) Run() error {
	if cmd.APIKey == "" {
		return fmt.Errorf("no API key: set KNMI_OPEN_DATA_API_KEY")
	}
	const apiHost = "api.dataplatform.knmi.nl"
	api := "https://" + apiHost + "/open-data/v1/datasets"
	// The authenticated client never leaves the KNMI API origin (DESIGN.md 4.3).
	client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: stayOnHost(apiHost)}
	request, err := http.NewRequest(http.MethodGet,
		fmt.Sprintf("%s/%s/versions/%s/files/%s/url", api, cmd.Dataset, cmd.Version, url.PathEscape(cmd.File)), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", cmd.APIKey)
	// The platform asks every client to say who it is, the feasibility spike's
	// own downloads included (https://developer.dataplatform.knmi.nl/fair-use).
	request.Header.Set("User-Agent", opendata.UserAgent())
	response, err := client.Do(request)
	if err != nil {
		return apiFailure(cmd.File, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the KNMI Open Data API refused %s: %s", cmd.File, response.Status)
	}
	var link struct {
		TemporaryDownloadURL string `json:"temporaryDownloadUrl"`
	}
	if err := json.NewDecoder(response.Body).Decode(&link); err != nil {
		return fmt.Errorf("read the download link for %s: %w", cmd.File, err)
	}
	if link.TemporaryDownloadURL == "" {
		return fmt.Errorf("the KNMI Open Data API gave no download URL for %s", cmd.File)
	}

	// The download URL carries a temporary credential in its query string: it is
	// validated, fetched, and never repeated in a message (DESIGN.md 4.3).
	if err := validateDownloadURL(link.TemporaryDownloadURL); err != nil {
		return fmt.Errorf("the download URL for %s: %w", cmd.File, err)
	}
	// A signed link may legitimately hand off to a content delivery host, but
	// never over plaintext, where its temporary credential would be visible. The
	// platform asks every request to identify the application that makes it, the
	// signed transfer included (https://developer.dataplatform.knmi.nl/fair-use);
	// the API key stays off this request, because the link itself is the credential.
	downloadRequest, err := http.NewRequest(http.MethodGet, link.TemporaryDownloadURL, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", cmd.File, err)
	}
	downloadRequest.Header.Set("User-Agent", opendata.UserAgent())
	download, err := (&http.Client{Timeout: 2 * time.Minute, CheckRedirect: stayOnHTTPS}).Do(downloadRequest)
	if err != nil {
		return fmt.Errorf("download %s: %s", cmd.File, transportReason(err))
	}
	defer download.Body.Close()
	if download.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", cmd.File, download.Status)
	}
	if download.ContentLength > maxDownloadBytes {
		return fmt.Errorf("download %s: the server offers %d bytes, more than the %d byte limit", cmd.File, download.ContentLength, maxDownloadBytes)
	}
	if err := os.MkdirAll(cmd.Out, 0o755); err != nil {
		return err
	}
	target := filepath.Join(cmd.Out, cmd.File)
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	written, err := io.Copy(file, io.LimitReader(download.Body, maxDownloadBytes+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(target)
		return fmt.Errorf("write %s: %w", target, err)
	}
	if written > maxDownloadBytes {
		os.Remove(target)
		return fmt.Errorf("download %s: the response exceeded the %d byte limit", cmd.File, maxDownloadBytes)
	}
	fmt.Printf("downloaded %s (%d bytes)\n", target, written)

	if cmd.Dataset == harmonieDataset {
		// A HARMONIE parameter file is a different product with a different
		// reader: what "decoded" means for it is what `rvfeas harmonie` states.
		built, err := buildHarmonie(target, "", harmonieProvider, cmd.Dataset, cmd.Version, false)
		if err != nil {
			return fmt.Errorf("the downloaded file does not decode: %w", err)
		}
		reportHarmonie(built)
	} else {
		product, err := knmi.Open(target)
		if err != nil {
			return fmt.Errorf("the downloaded file does not decode: %w", err)
		}
		report(product, os.Stdout)
	}
	// The files carry no licence or attribution text of their own; usage terms
	// come from the catalogue record the download came from.
	fmt.Printf("usage terms: %s (KNMI Open Data catalogue record)\n", catalogueRecordURL(cmd.Dataset, cmd.Version))
	return nil
}

// catalogueRecordURL names the public catalogue page a product's source
// identity and licence come from, since the file itself carries neither. KNMI
// spells that page's identifier as the dataset name and a dotted version joined
// with dashes, with underscores also written as dashes: radar_forecast 2.0
// becomes radar-forecast-2-0 and nl_rdr_data_rtcor_5m 1.0 becomes
// nl-rdr-data-rtcor-5m-1-0. Both spellings were checked to resolve.
func catalogueRecordURL(dataset, version string) string {
	return "https://dataplatform.knmi.nl/dataset/" +
		strings.NewReplacer("_", "-", ".", "-").Replace(dataset+"-"+version)
}

// maxDownloadBytes bounds what a single product file may cost on disk: KNMI
// radar products here are well under a megabyte, and a runaway response must not
// fill the machine (DESIGN.md 4.2).
const maxDownloadBytes = 64 << 20

// validateDownloadURL accepts only an HTTPS URL without embedded credentials,
// so a signed link cannot be replayed over plaintext or with a key in its
// authority.
func validateDownloadURL(raw string) error {
	// A url.Parse error quotes the whole URL it was given, credential query
	// included, so the reason is not repeated here.
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("cannot be parsed as a URL")
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("scheme %q is not https", parsed.Scheme)
	}
	if parsed.User != nil {
		return errors.New("the URL embeds credentials")
	}
	if parsed.Host == "" {
		return errors.New("the URL has no host")
	}
	return nil
}

// stayOnHost keeps an authenticated request on one host, because the API key
// rides along to whatever a redirect points at. The host is named in the error
// without anything the URL carried beyond it.
func stayOnHost(host string) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if request.URL.Scheme != "https" || request.URL.Host != host {
			return fmt.Errorf("redirected to %s, which would receive the API key", request.URL.Host)
		}
		return nil
	}
}

// stayOnHTTPS lets a signed download link hand off to another host, but only
// over HTTPS.
func stayOnHTTPS(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if request.URL.Scheme != "https" {
		return fmt.Errorf("redirected to %s over plaintext", request.URL.Host)
	}
	return nil
}

// apiFailure describes a failed API request. Go wraps a refused redirect in an
// error that quotes the URL it was refused for, so the reason is extracted here
// rather than the chain being handed on to be printed (DESIGN.md 4.3).
func apiFailure(file string, err error) error {
	return fmt.Errorf("ask the KNMI Open Data API for %s: %s", file, transportReason(err))
}

// transportReason describes a failed request without repeating the URL it was
// made for, which http.Error quotes into the message.
func transportReason(err error) string {
	message := err.Error()
	if last := strings.LastIndexByte(message, '"'); last >= 0 {
		message = strings.TrimSpace(message[last+1:])
		message = strings.TrimPrefix(message, ":")
	}
	return strings.TrimSpace(message)
}

type decodeCmd struct {
	File string `arg:"" help:"KNMI product file." type:"path"`
	Out  string `help:"Write the contract here instead of stdout." type:"path"`
}

func (cmd *decodeCmd) Run() error {
	product, err := knmi.Open(cmd.File)
	if err != nil {
		return err
	}

	if cmd.Out == "" {
		report(product, os.Stdout)
		return nil
	}
	contract, err := verify.Build(product)
	if err != nil {
		return err
	}
	if err := verify.SaveContract(contract, cmd.Out); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", cmd.Out)
	report(product, os.Stdout)
	return nil
}

type compareCmd struct {
	File      string `arg:"" optional:"" help:"KNMI file to decode. Defaults to the file the reference contract names, beside it." type:"path"`
	Reference string `help:"Contract written by tools/knmi_reference/reference.py." required:"" type:"path"`
}

func (cmd *compareCmd) Run() error {
	want, err := verify.LoadContract(cmd.Reference)
	if err != nil {
		return err
	}
	filePath := cmd.File
	if filePath == "" {
		filePath = filepath.Join(filepath.Dir(cmd.Reference), want.Source.Name)
	}
	product, err := knmi.Open(filePath)
	if err != nil {
		return err
	}
	got, err := verify.Build(product)
	if err != nil {
		return err
	}

	differences, err := verify.Compare(got, want)
	if err != nil {
		return err
	}
	fmt.Printf("comparing %s (%s) with %s (%s)\n",
		got.Source.Name, got.ProducerName(), want.Source.Name, want.ProducerName())
	for _, difference := range differences {
		fmt.Println("  differs:", difference)
	}
	problems := verify.Check(got)
	for _, problem := range problems {
		fmt.Println("  check:", problem)
	}
	if len(differences) == 0 && len(problems) == 0 {
		fmt.Printf("identical: %d steps, %d probed cells, %d radars; %s\n",
			len(got.Steps), len(got.Probes), len(got.Geography.Radars), summary(got))
		return nil
	}
	return fmt.Errorf("%d differences and %d semantic problems", len(differences), len(problems))
}

type intervalsCmd struct {
	Forecast     string   `arg:"" help:"Forecast product file." type:"path"`
	Observations []string `arg:"" optional:"" help:"Accumulation product files to prove the periods against." type:"path"`
}

func (cmd *intervalsCmd) Run() error {
	product, err := knmi.Open(cmd.Forecast)
	if err != nil {
		return err
	}

	fmt.Printf("%s: reference time %s, horizon %s, %d steps of %v\n",
		product.Product,
		product.ReferenceTime.Format(time.RFC3339),
		product.ProductEnd.Format(time.RFC3339),
		len(product.Steps), product.Interval)

	accumulations := make([]*knmi.File, 0, len(cmd.Observations))
	for _, path := range cmd.Observations {
		accumulation, err := knmi.Open(path)
		if err != nil {
			return err
		}
		accumulations = append(accumulations, accumulation)
	}

	for i := range product.Steps {
		step := &product.Steps[i]
		fmt.Printf("step %2d  label %s  valid %s to %s", step.Index,
			orUnlabelled(step), step.ValidFrom.Format(time.RFC3339), step.ValidTo.Format(time.RFC3339))
		accumulation := covering(accumulations, step)
		if accumulation == nil {
			fmt.Println()
			continue
		}
		match, err := agree(step, accumulation)
		if err != nil {
			return err
		}
		fmt.Printf("  %s identical in %d of %d comparable cells, %d cells only in the forecast\n",
			match.rate(), match.agreed, match.compared, match.forecastOnly)
	}
	if len(accumulations) == 0 {
		fmt.Println("no accumulation products given: the periods above are read from the file, not proved against anything")
	}
	return nil
}

// covering returns the accumulation product whose own declared span is the
// period this step claims.
func covering(accumulations []*knmi.File, step *knmi.Step) *knmi.File {
	for _, product := range accumulations {
		if len(product.Steps) == 1 &&
			product.ReferenceTime.Equal(step.ValidFrom) && product.ProductEnd.Equal(step.ValidTo) {
			return product
		}
	}
	return nil
}

type matchResult struct {
	compared, agreed, forecastOnly int
}

func (m matchResult) rate() string {
	if m.compared == 0 {
		return "0 of 0 cells"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(m.agreed)/float64(m.compared))
}

func agree(forecast *knmi.Step, product *knmi.File) (matchResult, error) {
	if len(product.Steps) != 1 {
		return matchResult{}, fmt.Errorf("%s holds %d precipitation rasters; compare one period at a time",
			product.Path, len(product.Steps))
	}
	forecastValues, err := forecast.Values()
	if err != nil {
		return matchResult{}, err
	}
	observationValues, err := product.Steps[0].Values()
	if err != nil {
		return matchResult{}, err
	}
	if len(forecastValues) != len(observationValues) {
		return matchResult{}, fmt.Errorf("%s and %s cover different grids", forecast.Group, product.Path)
	}
	result := matchResult{}
	for i, sample := range forecastValues {
		depth, state := forecast.Calibration.DecodeRaw(sample)
		if state != knmi.Known {
			continue
		}
		other, otherState := product.Steps[0].Calibration.DecodeRaw(observationValues[i])
		switch otherState {
		case knmi.OutOfImage:
			result.forecastOnly++
		case knmi.Known:
			result.compared++
			if depth == other {
				result.agreed++
			}
		}
	}
	return result, nil
}

func report(product *knmi.File, out io.Writer) {
	fmt.Fprintf(out, "%s\n", product.Path)
	fmt.Fprintf(out, "  source   %s sha256 %s (%d bytes)\n", product.Source.Name, product.Source.SHA256, product.Source.Bytes)
	fmt.Fprintf(out, "  product  %s / %s, hdftag %s\n", product.Product, product.RasterProduct, product.HDFTagVersion)
	fmt.Fprintf(out, "  span     %s to %s, %d steps of %v\n",
		product.ReferenceTime.Format(time.RFC3339), product.ProductEnd.Format(time.RFC3339),
		len(product.Steps), product.Interval)
	fmt.Fprintf(out, "  grid     %d rows x %d columns, registration %s, display %s, %s rows\n",
		product.Geometry.Rows, product.Geometry.Columns, product.Geometry.Registration,
		product.Geometry.DisplayOrigin, rowsToward(product.Geometry.YSize))
	fmt.Fprintf(out, "  crs      %s\n", product.Geometry.Proj4)
	fmt.Fprintf(out, "  cells    %s per cell, missing %d, out of image %d\n",
		product.Steps[0].Calibration.Formula, product.Steps[0].Calibration.MissingRaw, product.Steps[0].Calibration.OutOfImage)
	if len(product.OtherParameters) > 0 {
		fmt.Fprintf(out, "  other    %s\n", strings.Join(product.OtherParameters, ", "))
	}
	fmt.Fprintf(out, "  radars   %d\n", len(product.Radars))
	fmt.Fprintf(out, "  first    step 1 valid %s to %s\n",
		product.Steps[0].ValidFrom.Format(time.RFC3339), product.Steps[0].ValidTo.Format(time.RFC3339))
	fmt.Fprintf(out, "  last     step %d valid %s to %s\n",
		product.Steps[len(product.Steps)-1].Index,
		product.Steps[len(product.Steps)-1].ValidFrom.Format(time.RFC3339),
		product.Steps[len(product.Steps)-1].ValidTo.Format(time.RFC3339))
}

func summary(contract *verify.Contract) string {
	return fmt.Sprintf("grid %dx%d, reference time %s, %v intervals",
		contract.Grid.Rows, contract.Grid.Columns, contract.Product.DatetimeStartUTC,
		time.Duration(contract.Steps[0].IntervalMinutes*float64(time.Minute)))
}

func orUnlabelled(step *knmi.Step) string {
	if !step.HasLabel {
		return "none"
	}
	return step.Label.Format(time.RFC3339)
}

func rowsToward(pixelSizeY float64) string {
	if pixelSizeY < 0 {
		return "southward"
	}
	return "northward"
}
