<!-- SPDX-License-Identifier: MIT -->

# KNMI forecast domain mask

Decision for [#24](https://github.com/Jasper-Ben/RainVector/issues/24) and [ADR 0008](../adr/0008-carry-an-explicit-domain-mask.md): use the full precipitation raster from KNMI's [five-minute radar/gauge accumulation 1.0](https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-1-0) ending at the reference time of the [nowcast 2.0](https://dataplatform.knmi.nl/dataset/radar-forecast-2-0). Both datasets are KNMI Radarteam, [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). The mask describes where the composite supplies an estimate, not its accuracy or a promise of future radar visibility.

## Acquisition and failure behavior

- **Hosted or self-hosted cache:** after resolving a nowcast revision, read its UTC reference time `T`. Fetch `nl_rdr_data_rtcor_5m/1.0/RAD_NL25_RAC_RT_<T as YYYYMMDDHHMM>.h5`, the accumulation covering `[T−5 min, T)`. Both downloads are for the fixed region. Normalize before publishing; include a single mask for all steps and both source revisions in the immutable snapshot. The cache client downloads that snapshot, not another KNMI file.
- **Direct access:** resolve the same two KNMI products and verify their pairing at refresh using the same Go provider code as cache ingestion. No cache endpoint, route coordinates, trip times or departure window are inputs to either request. `rvfeas domain-mask <forecast>` shows the exact companion, using the reference time inside the forecast instead of its local filename.
- **Pairing:** require the exact accumulation interval, identical grid layout, projection and radar metadata, and matching precipitation scaling and step-1 values at every covered cell. Both precipitation sentinels (out-of-image and missing) exclude cells; a known zero inside remains covered unless the forecast step itself is missing. The quality raster is not coverage: on 15 October 2026 at 18:00Z it had no numeric quality cells even though precipitation had 470,237 valid dry cells.
- **Revision guard:** an old forecast's outside zero can match a newly covered dry zero in a corrected accumulation. KNMI exposes `created` and `lastModified` for each file through the [Open Data listing](https://developer.dataplatform.knmi.nl/open-data-api), but no shared revision ID. Accept only original publications (`created == lastModified` for both) with the accumulation published at or after `T` and strictly before the forecast. Resolve both records by exact filename and recheck them after download; require stable records and matching byte sizes. This relies on KNMI reporting overwrites, not on equal zeros. Reject missing or ambiguous revision evidence, including same-time corrections, unless there is independently verified pairing provenance. That exception is now built: a retrieval that brackets each download with two agreeing listing resolutions may accept a rewritten file's records, because the pairing is then re-verified by content at every covered cell rather than inferred from timestamps, and this is how `rainvector-cache ingest` and `rainvector refresh` install a corrected file at the same reference time. The exception is bounded to exactly what the bracket proves: a corrected accumulation is accepted only beside a forecast last re-issued strictly after the correction, because a mask that moved after the forecast's last word leaves the forecast's zeros answering the coverage that no longer stands — the trap this section started from, which no bracket reaches. One-sided mask corrections stay refused. All 38 tested pairs met the original-publication rule; the [listing records](../../testdata/knmi/domain-mask-revisions.json) are retained with the evidence.
- **Missing, corrupt or incompatible companion:** reject the pair, retain the previous complete snapshot from the same source if present, and report refresh failure. With no complete snapshot or outside its remaining validity, there is no estimate. A cache client must likewise reject an absent or invalid mask. There is no nearest-time, geometry or last-mask fallback. Within a valid snapshot, a masked cell with nonzero interpolation weight makes that sample unknown, so a departure touching it cannot be fully covered and is not ranked.

The outage regression exercises the provider seam with two real files. At row 150, column 100 the raw nowcast reports zero in the first forecast interval. That cell is covered in the normal baseline but excluded in the outage accumulation. Masked decoding returns out-of-image there and known zero at row 382, column 350 in the same interval. The tests also reject an accumulation only five minutes newer, a shifted grid, and mismatched radar status or analysis. They test the data delivered to an evaluator, not a yet-unimplemented departure comparison or cache wire format.

## Observed boundary

The [full sample](knmi-domain-mask-sample.csv) covers 53 distinct accumulation frames: four seasons, dry and wet conditions, low and high visibility, and multiple radar interruptions. For 38 frames a same-time 2.0 forecast was included. h5py read the precipitation sentinels independently and the Go mask matched it cell for cell in all 38 pairs: **0 cells and 0 km disagreement**, including the outage and return to normal coverage. No precipitation-missing cells occurred in this sample. The other 15 observations inform boundary movement, not Go-to-h5py pair agreement.

The table compares with the normal `202612130600` accumulation mask (65,263 out-of-image cells). A false-covered cell is one this static mask would admit while the observed composite excludes it; false-unknown is the reverse. Distances are maximum distances from changed cell centres to the nearest excluded cell centre in the *other* mask, in projected kilometres, not distances to a radar. Grid axes are approximately 1 km/cell, so cell counts are also approximately projected square kilometres. PROJ measured at most 0.022 km of cell-centre shift between the sampled historical and modern grid descriptors, so nearest-cell alignment by index is unambiguous for this comparison. Runtime pairing is stricter: it will not mix descriptors.

| Accumulation ending UTC | Condition | False covered (cells / max km) | False unknown (cells / max km) |
| --- | --- | ---: | ---: |
| 2026-02-15, 05-15, 08-15; 00, 06, 12, 18Z each | Four frames per season, all radars contributing; 3,771–224,858 positive cells | 1 / 1.000 in each | 0 / 0 |
| 2026-10-14 06:00 and 10:00 | Dry, light winds; fog cleared between frames | 0 / 0 | 0 / 0 |
| 2026-10-14 12:00 and 10-15 12:00 | Den Helder flagged not contributing | 55,197 / 129.541 in each | 0 / 0 |
| 2026-10-15 15:00 and 16:00 | Den Helder contributing again; Borkum not contributing | 807 / 7.810 in each | 0 / 0 |
| 2026-10-15 17:00 and 18:00 | All eight contributing again, baseline recovered | 0 / 0 | 0 / 0 |
| 2024-05-30 16:40 | Herwijnen not contributing during KNMI's documented outage | 4,066 / 54.452 | 11 / 1.000 |
| 2024-05-30 16:45 → 17:00 | Herwijnen flag returned first; the mask caught up by 17:00 | 4,066 / 54.452 → 345 / 7.616 | 11 / 1.000 |

**Visibility.** In [KNMI hourly observations](https://www.knmi.nl/nederland-nu/klimatologie/uurgegevens), station 260 (De Bilt) on 14 October saw 800–900 m visibility and fog at 06Z versus 29–30 km at 10Z. Wind was 2 m/s hourly mean and precipitation 0 mm at both hours. Both radar frames had all eight radars contributing and identical coverage. The large loss two hours later coincided with Den Helder no longer contributing, and persisted in good surface visibility: De Bilt saw 35–40 km at 12Z the next day. This is a surface visibility comparison, not proof that beam blockage or attenuation never changes coverage.

**Outages and return.** The [KNMI Herwijnen notice](https://www.knmi.nl/over-het-knmi/nieuws/storing-neerslagradar-in-herwijnen) dates service restoration to 18:40 local (16:40Z). Direct comparison of the 16:40Z and 16:45Z masks shows 0 cells changed when the flag returned. By 17:00Z, 3,721 cells regained coverage as far as 54.452 projected km from the remaining exclusions, with no losses. KNMI also reported implausibly dry radar imagery early in the outage. A mask cannot detect every erroneous estimate inside the domain, and the radar flags alone do not describe the boundary.

**Product changes.** Around the [announced QPE processing changes](https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-tar-1-0) at 10:45Z on 31 January 2023 and 14:40Z on 18 November 2024, the immediate before/at samples respectively differ by 0 cells / 0 km. That is not a guarantee: the 2023 masks already excluded 39,856 cells beyond the modern baseline. Forecast 1.0 and 2.0 are not interchangeable. [KNMI documents](https://developer.dataplatform.knmi.nl/deprecation-radar-forecast-1-0) different inputs and units (two-radar reflectivity vs eight-radar precipitation). The same-time 1.0 file `RAD_NL25_PCP_FM_202610151200.h5` had zero occurrences of its out-of-image code 255 and 533,903 occurrences of its missing code 0 in the first raster. It does not expose a comparable boundary; the 2.0 companion excluded 120,460 cells. Unknown product versions need an explicit pairing and validation decision, even if dimensions match.

**Staleness.** Permit **zero offset** between accumulation end and forecast reference time. Direct comparisons found three newly excluded cells (1.000 projected km from the former exclusions) from 10:45Z to 10:50Z on 31 January 2023 and 55,197 newly excluded cells (129.541 km) from 10:00Z to 12:00Z on 14 October 2026; neither comparison regained any cells. There is no measured safe reuse window. Retain the mask with its original snapshot, even if that snapshot is stale; coverage expires with forecast validity, not with the wall-clock time since the accumulation download.

## Refresh cost and reproduction

| Path | Extra files and transfer | Extra decode / retained mask |
| --- | --- | --- |
| Cache publisher or direct access, new pair | One HDF5 file, one API link resolution and one download. 39,457–223,596 bytes, median 44,160 bytes over the 38 pairs (the broader 53-observation archive sample reached 926,245 bytes). File listings validate both revisions before and after retrieval; the initial forecast discovery can supply its first record, leaving three additional listing lookups if each record fits on the first page. | Desktop Go: 25.3–29.3 ms/op for opening the outage accumulation, reading it and the already-open forecast's analysis, validating and packing the mask. No network time. |
| Hosted or self-hosted cache client | No extra request; one mask in the immutable payload. | 535,500 bits = 66,938 uncompressed bytes, inside a payload of 33,773 to 830,331 bytes for the three attributed pairs ([measured](knmi-snapshot-encoding.md)); opening and sampling one position costs 50–105 ms and a whole-horizon sweep 113–137 ms on this machine, with 28 MiB of heap. The mask arrives as its own bitmap, so no accumulation file is fetched or paired on this path. |
| Refresh with neither source revision changed | No extra source file download or decode. | Leave the installed weather data unchanged. |

**Direct-access retention.** Until the v1 cutover, the CLI retains the two raw HDF5 files and `revisions.json` and repeats pairing when it opens them for evaluation. After the cutover, direct access retains only the last good normalized snapshot for its weather source, including its original domain mask and both products' provenance, in the same format as cached forecasts ([ADR 0005](../adr/0005-publish-immutable-forecast-snapshots.md#direct-access-retention)). The desktop timings above measure raw HDF5 pairing, not normalized snapshot reads or Android performance.

With the repository's Nix shell active, reuse the committed fixtures or obtain the other files by name using [the KNMI Open Data API](https://developer.dataplatform.knmi.nl/open-data-api). The sample gives SHA-256 for each input: paired forecasts are named by replacing `_RT_` with `_FM_`. An empty forecast digest denotes an observation-only row. Keep the two products in the same directory for the evidence run. The signed URLs are not provenance and must not be logged.

```sh
go build -o /tmp/rvfeas ./cmd/rvfeas
# With the KNMI key in KNMI_OPEN_DATA_API_KEY, for each missing sample file:
/tmp/rvfeas fetch --dataset nl_rdr_data_rtcor_5m --version 1.0 \
  --file RAD_NL25_RAC_RT_202610151200.h5 --out /tmp/knmi-pairs
/tmp/rvfeas fetch --dataset radar_forecast --version 2.0 \
  --file RAD_NL25_RAC_FM_202610151200.h5 --out /tmp/knmi-pairs
python tools/knmi_domain_mask/series.py --rvfeas /tmp/rvfeas \
  --revisions testdata/knmi/domain-mask-revisions.json \
  --baseline /tmp/knmi-pairs/RAD_NL25_RAC_RT_202612130600.h5 \
  /tmp/knmi-pairs/RAD_NL25_RAC_RT_*.h5
go test ./internal/provider/knmi -run '^TestMaskedForecast' \
  -bench '^BenchmarkPairDomainMask$' -benchtime=250ms -count=3
```

For the direct transition comparisons, run `series.py` with just the later frame as the observation and the earlier frame as `--baseline`. Read `static_false_covered` and `static_false_unknown` as lost and regained coverage respectively, with their corresponding maximum distances.

The visibility rows can be reproduced from KNMI's [2026 hourly ZIP](https://cdn.knmi.nl/knmi/map/page/klimatologie/gegevens/uurgegevens/jaar.zip): select station 260 and the UTC hours above, reading `VV` (visibility code), `M` (fog), `FH` (hourly mean wind), and `RH` (precipitation); midnight is hour 24 on the previous date. Radar status and rasters come from the HDF5 files, independently of the surface stations.
