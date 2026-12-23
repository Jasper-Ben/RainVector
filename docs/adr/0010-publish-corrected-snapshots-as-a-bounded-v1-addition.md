# Publish corrected snapshots as a bounded, explicit break for clients that predate corrections

Issue #11 made a corrected KNMI product installable: a retrieval that brackets a
download between two agreeing listing resolutions may accept a file KNMI rewrote
after publication, and the cache publishes the verified pair as a new snapshot of
the same reference time. The pairing check that runs on every reader, however,
must be able to tell "the provider rewrote this file and a bracket verified the
bytes" from "this record is unverifiable", and inside the v1 metadata schema
there is no way to say the first sentence: the timestamps-equal rule (the
integrity gate of ADR 0005's provenance checks, deliberately strict) refuses any
record whose `lastModified` differs from its `created` no matter what accompanies
it, and every alternative encoding that hides the fact — restating the
modification instant as the creation instant, omitting the pair's records,
carrying the fact in a prose field — either fails a documented re-check rule or
teaches the reader to disbelieve the records that remain. So the payload says
what it did: a source record of a bracketed, rewritten file gains `bracketed:
true`, and the accumulation and its forecast are only listed that way together,
with the forecast re-issued strictly after the mask moved.

That field is a compatibility break, and this ADR states the decision to accept
it rather than pretend it is not one. A client that predates corrections refuses
a corrected payload as unreadable — the same response the strict decoder already
gives to any malformed or future payload — and keeps its last good snapshot
(ADR 0006's rule for what a cache may do with content it cannot check). Payloads
of original publications are byte-identical to what the same bytes produced
before #11: the encoder stamps the field only where a record dates a rewrite, so
the break exists exactly on payloads that did not exist before #11. The exposure
has a bound, and it is stated honestly: an older client recovers when the cache
next publishes a pair that client can read, not when KNMI next publishes a file.
At KNMI's cadence and a cache's default settings that window is about five
minutes; in a polling-only deployment whose operator raised `--poll-interval`
toward its one-hour cap it is fifty-odd to sixty minutes even while KNMI
publishes normally; and for as long as the cache cannot pair any newer file — a
newer forecast whose accumulation has not arrived refuses publication — the
correction stays latest regardless of what the provider does. The residual
worst case is a provider that publishes a correction and then stops publishing
entirely: older clients then have no readable content until publication
resumes. That is the whole of the harm, and it was accepted knowingly.

Two alternatives were rejected. A format v2 would be the letter of
`docs/protocol.md`'s versioning sentence, but the version lives in every path,
which makes v2 a second protocol document, a second payload pipeline, and a
standing obligation to serve both formats for as long as any old client exists —
a permanent tax on every future change, paid to protect a five-minute stale
window in clients that are, by construction, no longer upgrading. And publishing
original-pair-only payloads (never a correction) was rejected by the feature it
would have removed: an accumulation KNMI corrected is precisely the case where
the previous snapshot is wrong, and refusing to distribute the correction to
protect an old client's preference to remain wrong in place is not a freshness
rule anyone asked for. Deployments that must not skip a beat under that residual
case should keep their clients updated: the refusal is safe but silent, and the
connection checks an older client can make (the catalog, the manifest) all still
pass — it is the installation step, not the connection, that requires the newer
client.
