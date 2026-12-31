package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hbmartin/podcast-backend/crawler"
	"github.com/hbmartin/podcast-backend/db"
	"github.com/hbmartin/podcast-backend/metrics"
	"github.com/hbmartin/podcast-backend/pcerrors"
	pb "github.com/hbmartin/podcast-backend/protos/api"
	"github.com/hbmartin/podcast-backend/transcripts"
)

// Compressed body caps (docs/AppAttest.md §4) enforced by the attest middleware.
const (
	MaxContributeBody = 3 << 20  // 3 MiB
	MaxSightingBody   = 64 << 10 // 64 KiB
	maxVTTBytes       = 2 << 20  // decompressed VTT cap (docs/TranscriptContributions.md §4)
	maxFingerprint    = 512 << 10
	durationTolerance = 0.20 // cue span must be within ±20% of episode duration
)

// Per-attribution daily rate limits (docs/TranscriptContributions.md §5).
const (
	contributionDailyLimit = 50
	sightingDailyLimit     = 200
	rateLimitWindow        = 24 * time.Hour
	rateLimitRetryAfter    = "3600"
)

// tokenishQueryName flags query parameters that likely carry a signed/expiring
// token, so a sighting URL bearing one is rejected (docs/TranscriptContributions.md §1).
var tokenishQueryName = regexp.MustCompile(`(?i)(token|sig|signature|key|auth|session|expires|policy)`)

// vttCueLine matches a WebVTT/SRT cue timing line and captures the end time.
var vttCueLine = regexp.MustCompile(`-->\s*((?:\d{1,2}:)?\d{1,2}:\d{2}[.,]\d{1,3})`)

var errTranscriptRateLimited = errors.New("transcript attribution rate limit exceeded")

// PostTranscriptContribute ingests a crowdsourced generated transcript
// (docs/TranscriptContributions.md §3, §4). The attest middleware has already
// verified any assertion and capped the compressed body.
func (h Handlers) PostTranscriptContribute(w http.ResponseWriter, r *http.Request) {
	if !h.CorpusEnabled || h.ObjectStore == nil {
		http.NotFound(w, r)
		return
	}
	req := &pb.TranscriptContributionRequest{}
	if err := bindProtoGzip(r, req); err != nil {
		pcerrors.Write(w, http.StatusBadRequest, pcerrors.AccessDenied, "invalid request")
		return
	}
	if req.EpisodeUuid == "" || req.PodcastUuid == "" {
		pcerrors.Write(w, http.StatusBadRequest, pcerrors.AccessDenied, "episode and podcast are required")
		return
	}

	// Validate the VTT (decompress, non-empty, cue span within tolerance).
	if len(req.Vtt) > maxVTTBytes {
		reject(w, "size")
		return
	}
	vtt, err := gunzipCapped(req.Vtt, maxVTTBytes)
	if err != nil || len(bytes.TrimSpace(vtt)) == 0 {
		reject(w, "vtt")
		return
	}
	d := req.EpisodeDurationSeconds
	if math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
		reject(w, "duration")
		return
	}
	end, ok := maxCueEndSeconds(vtt)
	if !ok {
		reject(w, "vtt")
		return
	}
	if end < d*(1-durationTolerance) || end > d*(1+durationTolerance) {
		reject(w, "duration")
		return
	}

	// Validate the fingerprint (decompress, decodes as JSON, non-empty).
	if len(req.Fingerprint) > maxFingerprint {
		reject(w, "size")
		return
	}
	var fp []byte
	if len(req.Fingerprint) > 0 {
		fp, err = gunzipCapped(req.Fingerprint, maxFingerprint)
		if err != nil || !json.Valid(fp) || len(bytes.TrimSpace(fp)) < 2 {
			reject(w, "fingerprint")
			return
		}
	}

	attribution, attributionID := attribution(r)

	var createdAt *time.Time
	if req.CreatedAt != nil {
		t := req.CreatedAt.AsTime()
		createdAt = &t
	}

	language, err := normalizeCorpusLanguage(req.Language)
	if err != nil {
		reject(w, "language")
		return
	}
	transcriptHash := sha256.Sum256(vtt)
	transcriptHashString := hex.EncodeToString(transcriptHash[:])
	transcriptKey := "corpus/transcripts/" + transcriptHashString + ".vtt"
	if err := h.ObjectStore.Put(r.Context(), transcriptKey, vtt, "text/vtt"); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	artifacts := []db.CorpusArtifactInput{{Kind: "transcript", ObjectKey: transcriptKey, ContentHash: transcriptHashString, MediaType: "text/vtt", Format: "vtt", ByteLength: int64(len(vtt)), Language: language, Source: "contribution"}}
	if len(fp) > 0 {
		fingerprintHash := sha256.Sum256(fp)
		fingerprintHashString := hex.EncodeToString(fingerprintHash[:])
		fingerprintKey := "corpus/fingerprints/" + fingerprintHashString + ".json"
		if err := h.ObjectStore.Put(r.Context(), fingerprintKey, fp, "application/json"); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		artifacts = append(artifacts, db.CorpusArtifactInput{Kind: "fingerprint", ObjectKey: fingerprintKey, ContentHash: fingerprintHashString, MediaType: "application/json", Format: "fingerprint-compact-v2", ByteLength: int64(len(fp)), Language: language, Source: "contribution"})
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	attachmentToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(attachmentToken))
	repository, ok := h.Queries.(contributionCorpusStore)
	if !ok {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	result, err := repository.CreateContributionCandidate(r.Context(), db.CreateContributionCandidateParams{
		EpisodeUuid: req.EpisodeUuid, PodcastUuid: req.PodcastUuid, Language: language, ContentHash: transcriptHashString,
		Attribution: attribution, AttributionID: attributionID, VTTBlob: req.Vtt, FingerprintBlob: req.Fingerprint,
		Engine: req.Engine, ModelID: req.ModelId, AppVersion: req.AppVersion, Diarized: req.Diarized,
		EpisodeDurationSeconds: req.EpisodeDurationSeconds, CreatedAt: createdAt,
		AttachmentTokenHash: hex.EncodeToString(tokenHash[:]), Artifacts: artifacts,
		QuotaLimit: contributionDailyLimit, QuotaSince: time.Now().Add(-rateLimitWindow),
	})
	if errors.Is(err, db.ErrCorpusQuota) {
		writeTranscriptRateLimit(w)
		return
	}
	if err != nil {
		writeError(w, r, err)
		return
	}

	metrics.TranscriptContributions.WithLabelValues(normalizeEngineLabel(req.Engine)).Inc()
	writeProto(w, http.StatusOK, &pb.TranscriptContributionResponse{CandidateId: result.CandidateID, Sha256: transcriptHashString, AttachmentToken: attachmentToken})
}

// PostTranscriptSighting records a report of a publisher-provided transcript and
// schedules a server-side fetch of its content (docs/TranscriptContributions.md §3).
func (h Handlers) PostTranscriptSighting(w http.ResponseWriter, r *http.Request) {
	if !h.CorpusEnabled || h.ObjectStore == nil {
		http.NotFound(w, r)
		return
	}
	req := &pb.TranscriptSightingRequest{}
	if err := bindProtoGzip(r, req); err != nil {
		pcerrors.Write(w, http.StatusBadRequest, pcerrors.AccessDenied, "invalid request")
		return
	}
	if req.EpisodeUuid == "" || req.PodcastUuid == "" || !isTokenFreeURL(req.TranscriptUrl) {
		reject(w, "url")
		return
	}

	attribution, attributionID := attribution(r)

	params := db.InsertTranscriptSightingParams{
		EpisodeUuid:   req.EpisodeUuid,
		PodcastUuid:   req.PodcastUuid,
		TranscriptUrl: req.TranscriptUrl,
		Format:        req.Format,
		Language:      req.Language,
		Attribution:   attribution,
		AttributionID: attributionID,
	}
	var id int64
	err := h.withTranscriptQuota(r.Context(), "sighting", attribution, attributionID, sightingDailyLimit, func(q db.Querier) error {
		var insertErr error
		id, insertErr = q.InsertTranscriptSighting(r.Context(), params)
		return insertErr
	})
	if errors.Is(err, errTranscriptRateLimited) {
		writeTranscriptRateLimit(w)
		return
	}
	if err != nil {
		// Only the ON CONFLICT DO NOTHING no-row result is a duplicate; real
		// database failures must not be masked as a successful sighting.
		if errors.Is(err, pgx.ErrNoRows) {
			metrics.TranscriptSightings.WithLabelValues("duplicate").Inc()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeError(w, r, err)
		return
	}

	metrics.TranscriptSightings.WithLabelValues("accepted").Inc()
	h.scheduleSightingFetch(r.Context(), id)
	w.WriteHeader(http.StatusAccepted)
}

// scheduleSightingFetch enqueues the publisher fetch on the task queue, falling
// back to a bounded in-process goroutine when the queue is disabled (mirroring
// the push-delivery pattern).
// directFetchSem bounds concurrent in-process sighting fetches used when the
// task queue is disabled, so a burst cannot exhaust goroutines/DB connections.
var directFetchSem = make(chan struct{}, 8)

func (h Handlers) scheduleSightingFetch(ctx context.Context, sightingID int64) {
	if h.Queue != nil {
		if err := h.Queue.EnqueueSightingFetch(context.WithoutCancel(ctx), sightingID); err == nil {
			return
		}
	}
	select {
	case directFetchSem <- struct{}{}:
	default:
		slog.Warn("dropping in-process sighting fetch; concurrency limit reached", "sighting_id", sightingID)
		return
	}
	store := h.Queries
	go func() {
		defer func() { <-directFetchSem }()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := transcripts.FetchAndStore(ctx, store, sightingID); err == nil {
			_ = transcripts.PromoteFetchedSighting(ctx, store, h.ObjectStore, sightingID)
		}
	}()
}

// normalizeEngineLabel bounds the Prometheus engine label to a fixed set so an
// attacker-controlled engine string cannot create unbounded time series.
func normalizeEngineLabel(engine string) string {
	switch engine {
	case "whisperkit", "applespeech", "assemblyai", "openai", "elevenlabs", "gemini", "deepgram", "publisher":
		return engine
	case "":
		return "unknown"
	default:
		return "other"
	}
}

func reject(w http.ResponseWriter, cause string) {
	metrics.TranscriptRejections.WithLabelValues(cause).Inc()
	pcerrors.Write(w, http.StatusUnprocessableEntity, pcerrors.AccessDenied, "invalid transcript submission")
}

// attribution resolves the storage attribution: the account (valid Bearer) when
// present, otherwise the App Attest install key, otherwise anonymous.
func attribution(r *http.Request) (string, string) {
	if user := getUser(r.Context()); user != nil {
		return "user", user.UUID
	}
	if keyID := attestKeyID(r); keyID != "" {
		return "install", keyID
	}
	// Give each anonymous client its own daily-quota bucket keyed by a hash of
	// its address, so one unattested client cannot exhaust the shared quota and
	// lock out every other anonymous submitter (docs/TranscriptContributions.md
	// §5). Uses RemoteAddr (not spoofable X-Forwarded-*); behind a proxy this
	// degrades to a per-proxy bucket, never worse than a single global one.
	return "anonymous", anonymousAttributionID(r)
}

func anonymousAttributionID(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	sum := sha256.Sum256([]byte(host))
	return "ip:" + hex.EncodeToString(sum[:8])
}

func (h Handlers) withTranscriptQuota(
	ctx context.Context,
	kind string,
	attribution string,
	attributionID string,
	limit int64,
	insert func(db.Querier) error,
) error {
	return h.Queries.InTx(ctx, func(q db.Querier) error {
		lockKey := kind + ":" + attribution + ":" + attributionID
		if err := q.LockRateLimitBucket(ctx, lockKey); err != nil {
			return err
		}

		var count int64
		var err error
		cutoff := time.Now().Add(-rateLimitWindow)
		if kind == "sighting" {
			count, err = q.CountRecentSightingsByAttribution(ctx, db.CountRecentSightingsByAttributionParams{
				Attribution: attribution, AttributionID: attributionID, ReceivedAt: cutoff,
			})
		} else {
			count, err = q.CountRecentContributionsByAttribution(ctx, db.CountRecentContributionsByAttributionParams{
				Attribution: attribution, AttributionID: attributionID, ReceivedAt: cutoff,
			})
		}
		if err != nil {
			return err
		}
		if count >= limit {
			return errTranscriptRateLimited
		}
		return insert(q)
	})
}

func writeTranscriptRateLimit(w http.ResponseWriter) {
	metrics.TranscriptRejections.WithLabelValues("rate_limit").Inc()
	w.Header().Set("Retry-After", rateLimitRetryAfter)
	pcerrors.Write(w, http.StatusTooManyRequests, pcerrors.RateLimited, "rate limit exceeded")
}

// isTokenFreeURL re-validates a sighting URL server-side: http(s), no userinfo,
// and no query parameter that looks like a signed/expiring token
// (docs/TranscriptContributions.md §1).
func isTokenFreeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if u.User != nil {
		return false
	}
	// Reject non-public IP literals early using the crawler's shared SSRF
	// blocklist (the fetcher's dialer also blocks resolved private addresses
	// as defense in depth).
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !crawler.IsPublicFetchAddress(addr) {
		return false
	}
	for name, values := range u.Query() {
		if tokenishQueryName.MatchString(name) {
			return false
		}
		for _, v := range values {
			if len(v) >= 16 {
				return false
			}
		}
	}
	return true
}

func gunzipCapped(data []byte, limit int) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(out) > limit {
		return nil, errors.New("decompressed body exceeds limit")
	}
	return out, nil
}

// maxCueEndSeconds returns the latest cue end time in a WebVTT/SRT body, and
// whether at least one cue was found.
func maxCueEndSeconds(vtt []byte) (float64, bool) {
	matches := vttCueLine.FindAllSubmatch(vtt, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var max float64
	for _, m := range matches {
		if s, ok := parseCueTimestamp(string(m[1])); ok && s > max {
			max = s
		}
	}
	return max, true
}

func parseCueTimestamp(s string) (float64, bool) {
	s = strings.Replace(strings.TrimSpace(s), ",", ".", 1)
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var total float64
	for _, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, false
		}
		total = total*60 + v
	}
	return total, true
}
