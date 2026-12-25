# Fixture provenance

`knmi-shortened-forecast.h5` is derived from
[`RAD_NL25_RAC_FM_202610151200.h5`](../../../testdata/knmi/RAD_NL25_RAC_FM_202610151200.h5),
from KNMI Open Data’s [radar forecast dataset, version 2.0](https://dataplatform.knmi.nl/dataset/radar-forecast-2-0).
Source: KNMI Radarteam, licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
See the [original fixture provenance](../../../testdata/knmi/PROVENANCE.md) for retrieval details.

The derivative keeps `image1` and `image2` unchanged and omits `image3` through `image25`.
In `overview`, `number_image_groups` was changed from 25 to 2 and
`product_datetime_end` from `2026-10-15T14:00:00Z` to `2026-10-15T12:05:00Z`.
The resulting forecast has a five-minute horizon instead of two hours.
