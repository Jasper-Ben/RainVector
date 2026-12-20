// Package verify states the comparison contract that proves the pure-Go KNMI
// decoder agrees with the reference tools, and checks the semantics that a
// field-by-field comparison cannot prove.
//
// Schema `rainvector-knmi-contract/v1` is written by both producers:
//
//   - internal/verify.Build: the Go decoder plus internal/geo
//   - tools/knmi_reference/reference.py: h5py plus PROJ
//
// The contract describes one file, so the two sides disagree only if one of
// them misreads the file or the projection.
package verify

import (
	"encoding/json"
	"fmt"
	"os"
)

// Schema names the contract layout.
const Schema = "rainvector-knmi-contract/v1"

// Contract is one file as read by one producer.
type Contract struct {
	Schema      string         `json:"schema"`
	Producer    map[string]any `json:"producer"`
	Source      Source         `json:"source"`
	CRS         CRS            `json:"crs"`
	Grid        Grid           `json:"grid"`
	Calibration Calibration    `json:"calibration"`
	Product     Product        `json:"product"`
	Steps       []Step         `json:"steps"`
	Probes      []Probe        `json:"probes"`
	Geography   Geography      `json:"geography"`
}

// Source identifies the file that produced the contract.
type Source struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// CRS is the coordinate reference system as the file states it.
type CRS struct {
	Proj4          string `json:"proj4"`
	ProjectionName string `json:"projectionName"`
	Units          string `json:"units"`
	DimensionUnits string `json:"dimensionUnits"`
	ParametricAxes string `json:"parametricAxes"`
}

// Grid is the raster geometry.
type Grid struct {
	Rows          int          `json:"rows"`
	Columns       int          `json:"columns"`
	OriginXKm     float64      `json:"originXKm"`
	OriginYKm     float64      `json:"originYKm"`
	PixelSizeXKm  float64      `json:"pixelSizeXKm"`
	PixelSizeYKm  float64      `json:"pixelSizeYKm"`
	Registration  string       `json:"registration"`
	DisplayOrigin string       `json:"displayOrigin"`
	RowsToward    string       `json:"rowsToward"`
	CellCenters   []CellCenter `json:"cellCenters"`
}

// CellCenter is the centre of one cell in projected and geographic coordinates.
type CellCenter struct {
	Row       int     `json:"row"`
	Col       int     `json:"col"`
	CenterXKm float64 `json:"centerXKm"`
	CenterYKm float64 `json:"centerYKm"`
	LonDeg    float64 `json:"lonDeg"`
	LatDeg    float64 `json:"latDeg"`
}

// Calibration is the shared scaling of the precipitation rasters.
type Calibration struct {
	Formula        string  `json:"formula"`
	Scale          float64 `json:"scale"`
	Offset         float64 `json:"offset"`
	Parameter      string  `json:"parameter"`
	MissingRaw     int     `json:"missingRaw"`
	OutOfImageRaw  int     `json:"outOfImageRaw"`
	RateMultiplier float64 `json:"rateMultiplier"`
}

// Product is what the file says about itself.
type Product struct {
	Name             string `json:"name"`
	ProductName      string `json:"productName"`
	DatetimeStartUTC string `json:"datetimeStartUTC"`
	DatetimeEndUTC   string `json:"datetimeEndUTC"`
	Missing          string `json:"missing"`
	HdftagVersion    string `json:"hdftagVersion"`
	ImageGroups      int    `json:"imageGroups"`
	RadarGroups      int    `json:"radarGroups"`
}

// Step is one raster and the interval it claims.
type Step struct {
	Index             int      `json:"index"`
	Group             string   `json:"group"`
	LabelUTC          *string  `json:"labelUTC"`
	ValidStartUTC     string   `json:"validStartUTC"`
	ValidEndUTC       string   `json:"validEndUTC"`
	IntervalMinutes   float64  `json:"intervalMinutes"`
	RawCRC32          int64    `json:"rawCrc32"`
	KnownCells        int      `json:"knownCells"`
	MissingCells      int      `json:"missingCells"`
	OutOfImageCells   int      `json:"outOfImageCells"`
	KnownRawSum       int64    `json:"knownRawSum"`
	AccumulationSumMm float64  `json:"accumulationSumMm"`
	StatsMin          float64  `json:"statsMin"`
	StatsMax          float64  `json:"statsMax"`
	ObservedMaxMm     *float64 `json:"observedMaxMm"`
}

// Probe is one cell read out of the raster, with its position on the ground.
type Probe struct {
	Step           int      `json:"step"`
	Row            int      `json:"row"`
	Col            int      `json:"col"`
	Raw            int      `json:"raw"`
	AccumulationMm *float64 `json:"accumulationMm"`
	RateMmPerHour  *float64 `json:"rateMmPerHour"`
	State          string   `json:"state"`
	CenterXKm      float64  `json:"centerXKm"`
	CenterYKm      float64  `json:"centerYKm"`
	LonDeg         float64  `json:"lonDeg"`
	LatDeg         float64  `json:"latDeg"`
}

// Geography ties the grid to places.
type Geography struct {
	Radars          []Radar      `json:"radars"`
	VisibleCentroid Centroid     `json:"visibleCentroid"`
	DeclaredCorners [][2]float64 `json:"declaredCorners"`
	GridCorners     [][2]float64 `json:"gridCorners"`
}

// Radar is one contributing radar, with its grid position.
type Radar struct {
	Name        string  `json:"name"`
	Operational int     `json:"operational"`
	LonDeg      float64 `json:"lonDeg"`
	LatDeg      float64 `json:"latDeg"`
	EKm         float64 `json:"eKm"`
	NKm         float64 `json:"nKm"`
	Col         float64 `json:"col"`
	Row         float64 `json:"row"`
}

// Centroid is the average position of the cells the composite can see.
type Centroid struct {
	LonDeg      float64 `json:"lonDeg"`
	LatDeg      float64 `json:"latDeg"`
	SampleCells int     `json:"sampleCells"`
}

// LoadContract reads a contract written by either producer.
func LoadContract(filePath string) (*Contract, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("verify: read %s: %w", filePath, err)
	}
	var contract Contract
	if err := json.Unmarshal(raw, &contract); err != nil {
		return nil, fmt.Errorf("verify: decode %s: %w", filePath, err)
	}
	if contract.Schema != Schema {
		return nil, fmt.Errorf("verify: %s has schema %q, want %q", filePath, contract.Schema, Schema)
	}
	return &contract, nil
}

// SaveContract writes a contract.
func SaveContract(contract *Contract, filePath string) error {
	raw, err := json.MarshalIndent(contract, "", " ")
	if err != nil {
		return fmt.Errorf("verify: encode contract: %w", err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(filePath, raw, 0o644); err != nil {
		return fmt.Errorf("verify: write %s: %w", filePath, err)
	}
	return nil
}

// ProducerName is the short name a producer gave itself.
func (c *Contract) ProducerName() string {
	if name, ok := c.Producer["name"].(string); ok {
		return name
	}
	return "unknown"
}
