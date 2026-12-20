# RainVector

RainVector helps cyclists and commuters decide **when to leave on a route they already plan to take**. It compares predicted rain along the route at different departure times. The initial focus is the Netherlands, using KNMI radar forecasts.

**Status: design and feasibility.** There is no app, CLI, or installable cache yet. The [first milestone](https://github.com/Jasper-Ben/RainVector/issues/2) is to validate real KNMI forecast files against reference tools before testing decoding on a Google-free Android device.

## What RainVector will do

Import a GPX route, set a speed or reuse recorded elapsed timings, and choose a departure window. RainVector will evaluate each candidate against the same forecast snapshot and report rain depth, wet duration, peak intensity, and forecast coverage. It will recommend a departure only when the forecast covers the entire trip. Missing data is not dry weather, and a recommendation is not a guarantee of staying dry.

RainVector evaluates existing routes. It does not choose roads, reroute trips, or provide turn-by-turn navigation. Android and a Go CLI are planned; OsmAnd users will be able to share or export GPX routes without installing a fork.

## Privacy and weather access

Route import, storage, and evaluation stay on the device. Refreshing weather is a separate, explicit action: clients download a fixed regional forecast, not weather queries based on the route or departure window. Cached forecasts can be evaluated offline. No RainVector account or Google Play Services is required by the design.

- **Hosted cache:** Use RainVector's public forecast distribution endpoint.
- **Self-hosted cache:** Use your own HTTPS endpoint. Planned deployments are Docker Compose with persistent local storage or Helm with external S3-compatible storage.
- **Direct access:** Use a personal KNMI API key without contacting RainVector infrastructure. Public availability depends on KNMI confirming this use and viable on-device decoding.

A refresh failure will not silently switch weather sources.

## Project links

- [MVP specification and implementation tickets](https://github.com/Jasper-Ben/RainVector/issues/1)
- [Domain glossary](GLOSSARY.md) and [architecture decisions](docs/adr/)

The GitHub specification and architecture decisions describe the current design; [DESIGN.md](DESIGN.md) is the original draft.

## License

RainVector's first-party work is licensed under the [MIT License](LICENSE). Upstream dependencies and weather data retain their own licenses and attribution requirements.
