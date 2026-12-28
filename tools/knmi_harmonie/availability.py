#!/usr/bin/env python3
"""Measure the availability of the KNMI HARMONIE Dutch-domain parameter dataset.

Issue Jasper-Ben/RainVector#47 asks whether at least 24 hours of usable forecast
remain from the moment a traveler asks. That depends on two published facts this
program measures rather than quotes: how long after its reference time a run is
actually published, and how often a run is missing.

The dataset's file listing is the evidence, and it is paginated: a call returns at
most `maxKeys` records and, when more remain, a `nextPageToken` to ask for the next
page. Reading one page is not a census — one page of this dataset is less than a
fifth of it, and an analysis of a first page quietly becomes an analysis of the most
recent files only. This program walks every page.

    nix develop
    export KNMI_OPEN_DATA_API_KEY=…          # a registered key; never committed
    python3 tools/knmi_harmonie/availability.py \
        --out testdata/knmi/harmonie/availability.json

Only `filename`, `size`, `created` and `lastModified` are read. The signed download
URLs the API returns on this call are dropped as they arrive: they carry a token, and
the availability of a dataset is not a secret worth a credential in a fixture. The
record written is therefore safe to commit, and a reader can check it against the
provider without any tooling from this repository beyond the two calls below.

What is reported per run: how many files arrived, their total size, when the first
and last of them appeared, the delay from the reference time to that last file, and
how many of the files were later rewritten (`created` differs from `lastModified`).
The delay of the *whole* run is what matters to a traveler, because a run whose last
parameter has not landed cannot be turned into a snapshot; the delay of the one
precipitation file is reported beside it, because that is the file RainVector would
fetch if fetching one file were enough.
"""

import argparse
import datetime as dt
import json
import os
import re
import statistics
import urllib.error
import urllib.parse
import urllib.request

API = "https://api.dataplatform.knmi.nl/open-data/v1/datasets"
DEFAULT_DATASET = "uwcw-ha-det-nl-s1"
DEFAULT_VERSION = "1.0"
KEY_ENVIRONMENT = "KNMI_OPEN_DATA_API_KEY"

# One run's reference time is written into every file name of the run, in the format
# the file's own `time_fmt` attribute states.
REFERENCE = re.compile(r"uwcw-ha-det-nl-2km_(\d{8}T\d{2})_")
PRECIPITATION = "total-precipitation-accumulation-01h-gl"

HORIZON_HOURS = 60  # what the provider states for this product


USER_AGENT = "RainVector/availability (+https://github.com/Jasper-Ben/RainVector)"


class RefuseRedirect(urllib.request.HTTPRedirectHandler):
    """Never carry a key across a redirect.

    The default handler copies the Authorization header to the new address, which
    would put a registered key anywhere the platform's gateway chooses to send the
    request. The Go client refuses redirects off the API host for the same reason;
    here the answer is to stop and say so, because a listing that moves is a change
    worth a human reading rather than a detail to follow.
    """

    def redirect_request(self, request, response, code, message, new, headers):
        raise urllib.error.HTTPError(new, code,
                                     "the Open Data API redirected a request that carried a key; "
                                     "refusing to send the key there", None, None)


OPENER = urllib.request.build_opener(RefuseRedirect())


def get(url, key):
    request = urllib.request.Request(url, headers={
        # KNMI's fair-use policy asks every client to identify itself
        # (https://developer.dataplatform.knmi.nl/fair-use).
        "User-Agent": USER_AGENT,
        "Authorization": key,
    })
    with OPENER.open(request, timeout=60) as response:
        deprecation = response.headers.get("X-KNMI-Deprecation")
        return json.loads(response.read()), deprecation


def pages(dataset, version, key, page_size=1000, cap=200):
    """Every file record of the dataset, walking the documented `begin` cursor.

    The listing's own continuation token is not honoured: asked with one, the API
    answers with the same page again, so a token walk spins while looking like
    progress. The cursor the documentation gives is `begin`, a filename to start
    after in the order asked for, which is deterministic. The loop therefore refuses
    to continue when a page does not move: a census that has seen the same file twice
    is not a census, and a quiet repeat is how the first attempt at this measurement
    came to report a fourth of the dataset as all of it.
    """
    cursor, calls = None, 0
    pages.deprecations = {}
    while True:
        arguments = {"maxKeys": str(page_size), "orderBy": "filename", "sorting": "asc"}
        if cursor:
            arguments["begin"] = cursor
        url = f"{API}/{dataset}/versions/{version}/files?" + urllib.parse.urlencode(arguments)
        page, deprecation = get(url, key)
        calls += 1
        # The deprecation header is only present when something is being deprecated,
        # so what is worth keeping is which values appeared, not that most responses
        # carried none.
        pages.deprecations[deprecation or "absent"] = pages.deprecations.get(deprecation or "absent", 0) + 1
        listed = page.get("files", [])
        # `begin` is inclusive, so the first record may be the cursor itself; every
        # name after that must be strictly later, in order, or the walk has repeated a
        # page or skipped one and would otherwise spend its whole request budget
        # reporting a census that is neither complete nor honest about being short.
        records = [item for item in listed if item["filename"] != cursor]
        # The whole page has to move, not merely its first record: a page that came
        # back out of order could put the cursor behind records already counted, and
        # the deduplication below would then hide the gap instead of reporting it.
        seen = [cursor] if cursor is not None else []
        seen.extend(item["filename"] for item in records)
        if any(later <= earlier for earlier, later in zip(seen, seen[1:])):
            raise SystemExit(f"the listing around {cursor or 'the first page'} was not in strictly "
                             "ascending filename order; refusing to report a census that may have "
                             "read a page twice or skipped one")
        if not records and page.get("isTruncated"):
            raise SystemExit("a truncated listing page held nothing new; the census is incomplete "
                             "and will not be reported as one")
        if not records:
            return
        yield records
        cursor = records[-1]["filename"]
        pages.made = calls
        if not page.get("isTruncated"):
            return
        if calls >= cap:
            raise SystemExit(f"the listing did not end within {cap} requests; raise --requests deliberately")


def moment(text):
    return dt.datetime.fromisoformat(str(text).replace("Z", "+00:00"))


def census(dataset, version, key, requests_allowed):
    runs, names = {}, set()
    pages.made = 0
    pages.deprecations = {}
    for records in pages(dataset, version, key, cap=requests_allowed):
        for record in records:
            # A listing record carries a name, a size, and two timestamps, and no
            # identifier to deduplicate by; the name is the identity here.
            if record["filename"] in names:
                continue
            names.add(record["filename"])
            match = REFERENCE.search(record["filename"])
            if not match:
                continue
            runs.setdefault(match.group(1), []).append(record)

    entries = []
    for name in sorted(runs):
        group = runs[name]
        base = dt.datetime.strptime(name, "%Y%m%dT%H").replace(tzinfo=dt.timezone.utc)
        created = sorted(moment(item["created"]) for item in group)
        precip = [item for item in group if PRECIPITATION in item["filename"]]
        entries.append({
            "referenceTime": base.strftime("%Y-%m-%dT%H:%M:%SZ"),
            "files": len(group),
            "bytes": sum(int(item["size"]) for item in group),
            "firstPublished": created[0].strftime("%Y-%m-%dT%H:%M:%SZ"),
            "lastPublished": created[-1].strftime("%Y-%m-%dT%H:%M:%SZ"),
            "publicationLagHours": round((created[-1] - base).total_seconds() / 3600, 3),
            "revised": sum(1 for item in group if item["created"] != item["lastModified"]),
            "precipitationFilePublished": precip[0]["created"] if precip else None,
            "precipitationFileLagHours": (round((moment(precip[0]["created"]) - base).total_seconds() / 3600, 3)
                                          if precip else None),
        })
    census.headers = dict(getattr(pages, "deprecations", {}))
    return entries, len(names), pages.made


def replay(entries):
    """What a traveler could actually use, walked through the arrivals.

    "Sixty hours minus the delay" answers a question nobody asks at a random moment:
    it asks about a run at the instant it lands. The number that matters is how much
    forecast is still ahead at the worst moment between two arrivals, and which run
    the cache could have had then. So every run's precipitation file is put on a
    timeline in the order it appeared, and at each moment the newest run on the shelf
    is the largest reference time published so far — not the run that happens to be
    first in the file names, because a late run can arrive after a newer one.

    The result is a measurement rather than a scenario: the horizon still ahead at
    each arrival and at the moment just before it, and the age of the run being spent.
    """
    arrivals = sorted((entry for entry in entries if entry["precipitationFilePublished"]),
                      key=lambda entry: str(entry["precipitationFilePublished"]))
    if len(arrivals) < 2:
        return {}

    at_arrival, before_arrival, ages = [], [], []
    newest = None
    learned = 0
    for entry in arrivals:
        published = moment(entry["precipitationFilePublished"])
        if newest is not None:
            # The moment just before this arrival, the run being spent is the one
            # already on the shelf, and its age is everything since its reference time.
            age = (published - newest).total_seconds() / 3600
            before_arrival.append(HORIZON_HOURS - age)
            ages.append(age)
        reference = reference_of(entry)
        if newest is None or reference > newest:
            newest, learned = reference, learned + 1
        age = (published - newest).total_seconds() / 3600
        at_arrival.append(HORIZON_HOURS - age)
        ages.append(age)

    ages.sort()
    def spread(values):
        return {"minimum": round(min(values), 2), "median": round(statistics.median(values), 2),
                "p90": round(values[int(0.90 * (len(values) - 1))], 2),
                "maximum": round(max(values), 2)}

    return {
        "precipitationFilesPublished": len(arrivals),
        "runsWhosePrecipitationFileNeverAppeared": sum(1 for entry in entries
                                                       if entry["precipitationFilePublished"] is None),
        "arrivalsThatBroughtANewerRun": learned,
        "hoursAheadWhenANewRunLands": spread(sorted(at_arrival)),
        "hoursAheadJustBeforeTheNextArrival": spread(sorted(before_arrival)),
        "ageOfTheNewestRunHours": {"minimum": round(ages[0], 2), "median": round(statistics.median(ages), 2),
                                    "p90": round(ages[int(0.90 * (len(ages) - 1))], 2),
                                    "p99": round(ages[int(0.99 * (len(ages) - 1))], 2),
                                    "maximum": round(ages[-1], 2)},
        "shareOfMomentsOlderThan": {f"{threshold}h": round(
            sum(1 for age in ages if age > threshold) / len(ages), 5) for threshold in (4, 5, 6)},
    }


def reference_of(entry):
    return dt.datetime.strptime(entry["referenceTime"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc)


def summarize(entries, records):
    lags = sorted(entry["publicationLagHours"] for entry in entries)
    precip_lags = sorted(entry["precipitationFileLagHours"] for entry in entries
                         if entry["precipitationFileLagHours"] is not None)
    first = moment(entries[0]["referenceTime"])
    last = moment(entries[-1]["referenceTime"])
    slots = int((last - first).total_seconds() // 3600) + 1
    present = {entry["referenceTime"] for entry in entries}
    missing = [(first + dt.timedelta(hours=step)).strftime("%Y-%m-%dT%H:%M:%SZ")
               for step in range(slots)
               if (first + dt.timedelta(hours=step)).strftime("%Y-%m-%dT%H:%M:%SZ") not in present]

    # What the target of story 69 actually depends on: the horizon still ahead of
    # the moment a traveler asks. The worst moment is just before the next run
    # replaces this one, and the age of the newest run is then its publication delay
    # plus the hour that has passed since.
    def horizon(lag, missed):
        return HORIZON_HOURS - lag - missed

    return {
        "runs": len(entries),
        "fileRecords": records,
        "windowFrom": entries[0]["referenceTime"],
        "windowTo": entries[-1]["referenceTime"],
        "hourlySlotsInThatWindow": slots,
        "missingReferenceTimes": missing,
        "publicationLagHours": {"minimum": lags[0], "median": statistics.median(lags),
                                 "mean": round(statistics.fmean(lags), 3),
                                 "p90": lags[int(0.9 * (len(lags) - 1))], "maximum": lags[-1]},
        "precipitationFileLagHours": {"minimum": precip_lags[0], "median": statistics.median(precip_lags),
                                       "maximum": precip_lags[-1]} if precip_lags else {},
        "runsLaterThanThreeHours": sum(1 for lag in lags if lag > 3),
        "revisedFiles": sum(entry["revised"] for entry in entries),
        "filesPerRun": sorted({entry["files"] for entry in entries}),
        "bytesPerRunMedian": statistics.median([entry["bytes"] for entry in entries]),
        "precipitationArrivals": replay(entries),
        # Arithmetic on the delay distribution, not a measurement: useful for asking
        # what a missed run would cost, useless as evidence of what travellers saw.
        "scenariosFromTheDelayDistribution": {
            "atPublication_medianDelay": round(horizon(statistics.median(lags), 0), 2),
            "justBeforeTheNextRun_medianDelay": round(horizon(statistics.median(lags), 1), 2),
            "oneMissedRun_medianDelay": round(horizon(statistics.median(lags), 2), 2),
            "twoMissedRuns_medianDelay": round(statistics.median(lags) and horizon(statistics.median(lags), 3), 2),
        },
        "oldestFileRecord": min(entry["firstPublished"] for entry in entries),
        "recentWindow": recent(entries),
    }


def recent(entries, days=30):
    """The same numbers for the last month, which is the cadence a traveler meets.

    Across the whole archive the product has changed: the number of files in a run
    ranges from 11 to 30, so a lag or a cadence measured over nine months is an
    average of several products. The recent window is what a forecast today inherits.
    """
    newest = moment(max(entry["referenceTime"] for entry in entries))
    since = newest - dt.timedelta(days=days)
    window = [entry for entry in entries if moment(entry["referenceTime"]) >= since]
    if not window:
        return {}
    lags = sorted(entry["publicationLagHours"] for entry in window)
    first = moment(window[0]["referenceTime"])
    last = moment(window[-1]["referenceTime"])
    slots = int((last - first).total_seconds() // 3600) + 1
    return {
        "days": days,
        "runs": len(window),
        "hourlySlotsInThatWindow": slots,
        "publicationLagHours": {"minimum": lags[0], "median": statistics.median(lags),
                                 "p90": lags[int(0.9 * (len(lags) - 1))], "maximum": lags[-1]},
        "filesPerRun": sorted({entry["files"] for entry in window}),
        "bytesPerRunMedian": statistics.median([entry["bytes"] for entry in window]),
        "revisedFiles": sum(entry["revised"] for entry in window),
    }


def reduce_to_record(entries, records, calls, dataset, version):
    """The census reduced to what answers the question.

    Six thousand run records say nothing to a reader; the distribution does. So the
    record keeps the summary, one line per month, the runs that took unusually long
    to appear, and the reference times that never appeared at all. Everything else is
    reproducible by running this program again, which is the point of measuring rather
    than quoting.
    """
    by_month = {}
    for entry in entries:
        month = entry["referenceTime"][:7]
        by_month.setdefault(month, []).append(entry)
    months = []
    for month in sorted(by_month):
        group = by_month[month]
        lags = sorted(entry["publicationLagHours"] for entry in group)
        first = moment(group[0]["referenceTime"])
        last = moment(group[-1]["referenceTime"])
        months.append({
            "month": month + "T00:00:00Z",
            "runs": len(group),
            "hourlySlotsInThatWindow": int((last - first).total_seconds() // 3600) + 1,
            "publicationLagHours": {"minimum": lags[0], "median": statistics.median(lags),
                                     "maximum": lags[-1]},
            "filesPerRun": sorted({entry["files"] for entry in group}),
            "revisedFiles": sum(entry["revised"] for entry in group),
        })
    return {
        "schema": "rainvector-harmonie-availability/v1",
        "dataset": dataset, "datasetVersion": version,
        "captured": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "method": ("every file record of the dataset, read with the cursor walk documented above; only "
                   "filename, size, created and lastModified were kept, and the signed download URLs "
                   "the API returns were dropped as they arrived"),
        "listingCalls": calls,
        "summary": summarize(entries, records),
        "months": months,
        "runsPublishedLaterThanFourHours": [entry for entry in entries
                                            if entry["publicationLagHours"] > 4],
    }



def main():
    parser = argparse.ArgumentParser(prog="availability.py",
                                     description="Measure HARMONIE publication delay and completeness")
    parser.add_argument("--dataset", default=DEFAULT_DATASET)
    parser.add_argument("--version", default=DEFAULT_VERSION)
    parser.add_argument("--out", help="where to write the record")
    parser.add_argument("--full", action="store_true",
                        help="include every run as its own record, which is thousands of lines and not what a reader needs")
    parser.add_argument("--requests", type=int, default=200,
                        help="how many listing calls the cursor walk may make; 1000 per hour is the key's quota")
    args = parser.parse_args()


    key = os.environ.get(KEY_ENVIRONMENT)
    if not key:
        raise SystemExit(f"{KEY_ENVIRONMENT} is not set; the file listing needs a registered key")

    entries, records, calls = census(args.dataset, args.version, key, args.requests)
    if not entries:
        raise SystemExit("the listing named no run of this product")
    record = reduce_to_record(entries, records, calls, args.dataset, args.version)
    record["deprecationHeadersObserved"] = getattr(census, "headers", {})
    if args.full:
        record["runs"] = entries
    text = json.dumps(record, indent=1)
    if args.out:
        with open(args.out, "w") as handle:
            handle.write(text + "\n")
    summary = record["summary"]
    print(f"{summary['runs']} runs, {summary['fileRecords']} file records in {record['listingCalls']} listing calls, "
          f"{summary['windowFrom']} to {summary['windowTo']} ({summary['hourlySlotsInThatWindow']} hourly slots)")
    print(f"  publication lag hours: min {summary['publicationLagHours']['minimum']}, "
          f"median {summary['publicationLagHours']['median']}, "
          f"p90 {summary['publicationLagHours']['p90']}, max {summary['publicationLagHours']['maximum']}")
    print(f"  missing reference times: {len(summary['missingReferenceTimes'])}; "
          f"revised files: {summary['revisedFiles']}; files per run: {summary['filesPerRun']}")
    replay = summary.get("precipitationArrivals") or {}
    if replay:
        print(f"  arrivals that brought a newer run: {replay['arrivalsThatBroughtANewerRun']} of "
              f"{replay['precipitationFilesPublished']}")
        print(f"  age of the newest run: {replay['ageOfTheNewestRunHours']}")
    if replay:
        print(f"  precipitation files published: {replay['precipitationFilesPublished']}, "
              f"runs whose one never appeared: {replay['runsWhosePrecipitationFileNeverAppeared']}")
        print(f"  hours ahead when a new run lands: {replay['hoursAheadWhenANewRunLands']}, "
              f"just before the next arrival: {replay['hoursAheadJustBeforeTheNextArrival']}")
    print("  scenarios from the delay distribution (arithmetic, not measurement):")
    for name, value in summary["scenariosFromTheDelayDistribution"].items():
        print(f"    {name}: {value} h ahead")
    if args.out:
        print(f"  wrote {args.out}")


if __name__ == "__main__":
    main()
