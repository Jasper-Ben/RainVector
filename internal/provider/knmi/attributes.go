package knmi

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/scigolib/hdf5"
)

// identify records what file a product was decoded from, so provenance travels
// with anything built from it.
func identify(filePath string) (Source, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return Source{}, fmt.Errorf("knmi: open %s: %w", filePath, err)
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return Source{}, fmt.Errorf("knmi: read %s: %w", filePath, err)
	}
	return Source{Name: path.Base(filePath), SHA256: fmt.Sprintf("%x", hash.Sum(nil)), Bytes: size}, nil
}

func readText(index *objectIndex, group, attribute string) (string, error) {
	value, err := read(index, group, attribute)
	if err != nil {
		return "", err
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimRight(typed, "\x00 "), nil
	case []byte:
		return strings.TrimRight(string(typed), "\x00 "), nil
	case []string:
		if len(typed) != 1 {
			return "", fmt.Errorf("knmi: %s/%s holds %d strings, want 1", group, attribute, len(typed))
		}
		return strings.TrimRight(typed[0], "\x00 "), nil
	default:
		return "", fmt.Errorf("knmi: %s/%s is %T, want text", group, attribute, value)
	}
}

func readInt(index *objectIndex, group, attribute string) (int, error) {
	value, err := read(index, group, attribute)
	if err != nil {
		return 0, err
	}
	switch typed := value.(type) {
	case int:
		return typed, nil
	case int8:
		return int(typed), nil
	case int16:
		return int(typed), nil
	case int32:
		return int(typed), nil
	case int64:
		return int(typed), nil
	case uint8:
		return int(typed), nil
	case uint16:
		return int(typed), nil
	case uint32:
		return int(typed), nil
	case uint64:
		return int(typed), nil
	default:
		return 0, fmt.Errorf("knmi: %s/%s is %T, want an integer", group, attribute, value)
	}
}

func readFloat(index *objectIndex, group, attribute string) (float64, error) {
	values, err := readFloats(index, group, attribute)
	if err != nil {
		return 0, err
	}
	if len(values) != 1 {
		return 0, fmt.Errorf("knmi: %s/%s holds %d numbers, want 1", group, attribute, len(values))
	}
	return values[0], nil
}

func readFloats(index *objectIndex, group, attribute string) ([]float64, error) {
	value, err := read(index, group, attribute)
	if err != nil {
		return nil, err
	}
	switch typed := value.(type) {
	case float32:
		return []float64{float64(typed)}, nil
	case float64:
		return []float64{typed}, nil
	case []float32:
		out := make([]float64, len(typed))
		for i, v := range typed {
			out[i] = float64(v)
		}
		return out, nil
	case []float64:
		return typed, nil
	default:
		// Integer-typed numeric attributes appear as integers.
		if single, ok := integerAsFloat(value); ok {
			return []float64{single}, nil
		}
		return nil, fmt.Errorf("knmi: %s/%s is %T, want numbers", group, attribute, value)
	}
}

func integerAsFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint16:
		return float64(typed), true
	case uint32:
		return float64(typed), true
	}
	return 0, false
}

// readCornerPairs reads geo_product_corners, which stores (lon, lat) degrees
// for the declared corners of the grid.
func readCornerPairs(index *objectIndex, group, attribute string) ([][2]float64, error) {
	values, err := readFloats(index, group, attribute)
	if err != nil {
		return nil, err
	}
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("knmi: %s/%s holds %d numbers, want longitude/latitude pairs", group, attribute, len(values))
	}
	corners := make([][2]float64, 0, len(values)/2)
	for i := 0; i < len(values); i += 2 {
		corners = append(corners, [2]float64{values[i], values[i+1]})
	}
	return corners, nil
}

func readTime(index *objectIndex, group, attribute string) (time.Time, error) {
	text, err := readText(index, group, attribute)
	if err != nil {
		return time.Time{}, err
	}
	return parseTagTime(text)
}

// read returns one attribute value. Group attributes are read while indexing
// the file; the library exposes a direct accessor for datasets, which is used
// on the spot.
func read(index *objectIndex, group, attribute string) (any, error) {
	object, ok := index.objects[group]
	if !ok {
		return nil, fmt.Errorf("knmi: %s is missing from the file", group)
	}
	if values, ok := index.attrs[group]; ok {
		value, ok := values[attribute]
		if !ok {
			return nil, fmt.Errorf("knmi: %s/%s is missing from the file", group, attribute)
		}
		if value == nil {
			return nil, fmt.Errorf("knmi: %s/%s is empty", group, attribute)
		}
		return value, nil
	}
	dataset, ok := object.(*hdf5.Dataset)
	if !ok {
		return nil, fmt.Errorf("knmi: %s/%s is missing from the file", group, attribute)
	}
	value, err := dataset.ReadAttribute(attribute)
	if err != nil {
		return nil, fmt.Errorf("knmi: %s/%s: %w", group, attribute, err)
	}
	if value == nil {
		return nil, fmt.Errorf("knmi: %s/%s is empty", group, attribute)
	}
	return value, nil
}

var months = map[string]time.Month{
	"JAN": time.January, "FEB": time.February, "MAR": time.March, "APR": time.April,
	"MAY": time.May, "JUN": time.June, "JUL": time.July, "AUG": time.August,
	"SEP": time.September, "OCT": time.October, "NOV": time.November, "DEC": time.December,
}

// parseTagTime reads the HDFAG timestamp form "20-DEC-2026;00:40:00.000".
// KNMI states these timestamps in UTC; the products carry no zone.
func parseTagTime(text string) (time.Time, error) {
	match := tagTimePattern.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return time.Time{}, fmt.Errorf("knmi: %q is not an HDFAG timestamp (DD-MMM-YYYY;HH:MM:SS)", text)
	}
	month, ok := months[match[2]]
	if !ok {
		return time.Time{}, fmt.Errorf("knmi: unknown month %q in %q", match[2], text)
	}
	numbers := make([]int, 0, 6)
	for _, raw := range append([]string{match[3], match[1]}, match[4:7]...) {
		value, err := strconv.Atoi(raw)
		if err != nil {
			return time.Time{}, fmt.Errorf("knmi: %q in %q: %w", raw, text, err)
		}
		numbers = append(numbers, value)
	}
	return time.Date(numbers[0], month, numbers[1], numbers[2], numbers[3], numbers[4], 0, time.UTC), nil
}
