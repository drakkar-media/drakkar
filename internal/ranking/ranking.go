// Package ranking scores and filters Usenet release candidates.
// The logic mirrors Radarr/Sonarr's QualityParser and custom-format approach:
// hard rejections first (bad source, size), then additive scoring for
// resolution, source, codec, audio, HDR, proper/repack, and recency.
package ranking

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxCandidateFailuresBeforeExclude must stay in sync with
// workflow.maxCandidateFailuresBeforeGiveUp (internal/workflow/service.go)
// -- that constant stops a candidate from ever getting a second real fetch
// attempt once its failure_count reaches this value, so ranking should
// treat it as effectively dead at the same point rather than only heavily
// penalizing it.
const maxCandidateFailuresBeforeExclude = 1

// compiledRegexCache memoizes regexp.Compile by pattern string. Exclude
// patterns, custom-format score-rule patterns, and block-rule regexes all
// come from a quality profile/custom-format list that's static for the
// duration of a search, but scoring runs once per candidate — without this
// cache the same handful of patterns were being recompiled from scratch on
// every single candidate. The pattern set is admin-configured and small, so
// this cache stays small in practice; it is still hard-capped
// (maxCompiledRegexes) because every edit of a pattern adds a new key that
// was otherwise kept for the life of the process.
var (
	compiledRegexCache       sync.Map // pattern string -> cachedRegex
	compiledRegexCount       atomic.Int64
	normalizedTextSeparators = strings.NewReplacer(
		".", " ", "_", " ", "-", " ",
		"[", " ", "]", " ",
		"(", " ", ")", " ",
		":", " ", ";", " ", ",", " ",
	)
)

type cachedRegex struct {
	re  *regexp.Regexp
	err error
}

func compileRegexCached(pattern string) (*regexp.Regexp, error) {
	if v, ok := compiledRegexCache.Load(pattern); ok {
		entry := v.(cachedRegex)
		return entry.re, entry.err
	}
	re, err := regexp.Compile(pattern)
	if compiledRegexCount.Add(1) > maxCompiledRegexes {
		compiledRegexCache.Clear()
		compiledRegexCount.Store(1)
	}
	compiledRegexCache.Store(pattern, cachedRegex{re: re, err: err})
	return re, err
}

const maxCompiledRegexes = 1024

// compilePatterns compiles a slice of regex strings, silently skipping invalid ones.
func compilePatterns(patterns []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		if r, err := compileRegexCached(p); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// ── Compiled regexes (Radarr/Sonarr QualityParser.cs patterns) ─────────────

// reStructuredRelease matches release names that have recognizable Usenet
// release markers (year, resolution, season/episode, streaming source, disc
// rip source). Titles that match are treated as readable — the title check
// applies even when TrustSource=true. Titles that don't match (random-looking
// obfuscated NZB subjects like "bGimprckUaaY.mkv") skip the title check as
// intended.
//
// The disc-rip alternation was added after a production incident: a DVD5 rip
// titled "Troy - The Odyssey dvd 5 dvdrip-EAGLE" had no year/resolution/
// season/streaming marker, so it was treated as obfuscated and got a free
// pass on title verification under TrustSource=true (ID-based search) even
// though its title was perfectly readable and for a wholly different work —
// it was then selected and symlinked in place of the real requested movie.
var reStructuredRelease = regexp.MustCompile(
	`(?i)(?:\b(?:19|20)\d{2}\b` + // year (1900–2099)
		`|\b\d{3,4}[piP I]\b` + // resolution: 720p, 1080i, 2160p
		`|\bS\d{1,2}E\d{1,2}\b` + // SxxExx episode marker
		`|\bS\d{2}\b` + // season pack Sxx
		`|\b(?:BluRay|WEB-DL|WEBRip|HDTV|AMZN|NF|DSNP|HULU|MAX|PCOK|ATVP|SHO)\b` + // streaming source
		`|\b(?:DVDRip|DVD5|DVD9|DVDR|BDRip|BRRip)\b)`) // disc-rip source tags

var (
	// proper/repack — word-boundary aware, matches -PROPER, PROPER., repack2, rerip
	reProper = regexp.MustCompile(`(?i)\b(proper)\b`)
	reRepack = regexp.MustCompile(`(?i)\b(repack\d?|rerip\d?)\b`)
	reReal   = regexp.MustCompile(`(?i)\b(REAL)\b`)

	// remux — handles BD.Remux, UHD.Remux, Hybrid-Remux (Radarr QualityParser)
	reRemux = regexp.MustCompile(`(?i)(?:(?:BD|UHD)[-_. ]?)?Remux|Hybrid[-_. ]?Remux`)

	// Dolby Vision — word boundary or separator, avoids false positives
	// Radarr custom-format pattern: dovi, dolby.vision, DV followed by separator
	reDV = regexp.MustCompile(`(?i)(?:\b(?:dovi|dolby[-_. ]?vision)\b|(?:^|[-_. \[])dv(?:[-_. \][]|$))`)

	// HDR10+ and HDR10
	reHDR10Plus = regexp.MustCompile(`(?i)\bHDR10\+|HDR10[Pp]\b`)
	reHDR10     = regexp.MustCompile(`(?i)\bHDR10?\b`)
	reHLG       = regexp.MustCompile(`(?i)\bHLG\b`)

	// BR-DISK / unencoded Blu-ray — Radarr rejects these massive raw rips
	// Detects: ISO, BDMV, COMPLETE.BLURAY, FULL.BLURAY, BD25, BD50, BD100
	reBRDisk = regexp.MustCompile(`(?i)\b(?:BDMV|BD(?:25|50|66|100)|COMPLETE[-_. ]?BLU[-_. ]?RAY|FULL[-_. ]?BLU[-_. ]?RAY|BD[-_. ]?ISO|BLU[-_. ]?RAY[-_. ]?ISO)\b`)

	// Streaming-service WEB-DL prefixes (Radarr: AMZN, NF, ATVP, DSNP, HMAX, PCOK, SHO)
	reStreamingService = regexp.MustCompile(`(?i)(?:amzn|amazon|nf|netflix|atvp|apple|dsnp|disney|hmax|hbo|pcok|sho|showtime|pmtp|paramount|crkl|crunchyroll|crav|crave|stan|bcore)[-_. ]web[-_. ]`)

	// Hardcoded/burned-in subtitles (trash source)
	reHardSubs = regexp.MustCompile(`(?i)\b(?:HC|SUBBED|HARDSUB)\b`)

	// Sample detection (more precise than simple Contains)
	reSample = regexp.MustCompile(`(?i)(?:^|[-_. \[(])sample(?:[-_. \])]|$)`)

	// Audio: Atmos (standalone or in TrueHD.Atmos)
	reAtmos  = regexp.MustCompile(`(?i)\bAtmos\b`)
	reTrueHD = regexp.MustCompile(`(?i)\bTrue[-_. ]?HD\b`)
	reDTSHD  = regexp.MustCompile(`(?i)\bDTS[-_. ]?(?:HD[-_. ]?(?:MA|HRA)|MA)\b|\bDTSHD\b|\bDTS[-_. ]?X(?:\b|\d)`)
	reDTS    = regexp.MustCompile(`(?i)\bDTS\b`)
	reDD     = regexp.MustCompile(`(?i)\b(?:EAC[-_. ]?3|DD\+|DDP(?:Atmos)?|E[-_. ]?AC[-_. ]?3)\b`)
	reAC3    = regexp.MustCompile(`(?i)\b(?:AC[-_. ]?3|DD2|Dolby[-_. ]?Digital)\b`)
	reAAC    = regexp.MustCompile(`(?i)\bAAC\b`)
	reFLAC   = regexp.MustCompile(`(?i)\bFLAC\b`)
)

// ── Public types ─────────────────────────────────────────────────────────────

// Candidate is a single release/NZB result to be scored against Requirements
// and Preferences. Fields are populated from indexer search results and,
// where noted, from prior selection history for the same library item.
type Candidate struct {
	ID           int64
	Title        string
	SizeBytes    int64
	Resolution   string
	Source       string
	Codec        string
	Language     string
	Indexer      string
	ReleaseGroup string
	UploadedAt   time.Time
	Degraded     bool
	FailureCount int
	Grabs        int
	IndexerScore int
	// IndexerPolicyScore is a static modifier from the indexer_policies table.
	// Loaded by the workflow service at search time and added directly to the score.
	IndexerPolicyScore int
}

// Requirements describes the media item a candidate must match: what title,
// year, and (for TV) season/episode the requested content actually is. These
// values drive the hard title/year/episode rejections in
// ScoreWithPreferences, independent of quality scoring.
type Requirements struct {
	Title         string
	MediaType     string
	Year          int
	SeasonNumber  int
	EpisodeNumber int
	// EpisodeYear: the specific requested episode's own air-date year, when
	// known (0 otherwise). Only meaningful for MediaType "episode". A
	// release matching this instead of Year (the show's first-air-date
	// year) is a legitimate match, not a wrong-show signal -- a long-running
	// show's later seasons air, and get release-tagged, years after the
	// show's debut. See the "episode" case below for how this and Year are
	// used together.
	EpisodeYear int
	// TrustSource: skip title check for ID-based searches (TMDB/IMDB/TVDB).
	// Obfuscated NZB subjects would otherwise wrongly reject valid results.
	TrustSource bool
	// AlternateTitles: additional titles to accept (e.g. "Avengers Assemble"
	// for UK release of "The Avengers"). Matches any one of these before
	// declaring wrong_title. Mirrors Radarr's AlternativeTitles check.
	AlternateTitles []string
	// RuntimeMinutes: used to convert TierMBPerMinuteLimits into expected total sizes.
	// When 0, per-tier MB/min checks are skipped (graceful degradation).
	RuntimeMinutes int
	// PostedNotBefore: a candidate uploaded before this moment cannot be the
	// requested content -- it was posted (well) before the episode/movie was
	// released, so it is a same-named older show or film, or a differently
	// numbered season. Zero disables the check. The caller already applies a
	// generous margin for regional and early releases.
	PostedNotBefore time.Time
}

// CustomFormat is a user-defined, regex-based scoring rule loaded from the
// custom_formats table, mirroring Radarr/Sonarr's custom format concept:
// when Pattern matches a candidate's title, Score is added to the candidate's
// total (may be negative).
type CustomFormat struct {
	Name    string
	Pattern string
	Score   int
	Enabled bool
	Source  string
}

// BlockRule is a release filter rule loaded from the release_block_rules table.
type BlockRule struct {
	ID           int64
	Type         string // "release_group" | "title_pattern" | "regex" | "missing_release_group"
	Pattern      string
	MediaType    string // "movie" | "tv" | "both"
	Action       string // "block" | "penalty"
	ScorePenalty int    // only used when Action == "penalty"
	Enabled      bool
	Source       string
	Note         string
}

// unifiedRule is the internal normalized form of both a CustomFormat and a BlockRule.
// It is constructed by buildUnifiedRules and evaluated in a single pass inside
// ScoreWithPreferences.
type unifiedRule struct {
	id          int64
	name        string // custom format name; empty for block rules
	patternType string // "regex" | "release_group" | "title_pattern" | "missing_release_group"
	pattern     string
	mediaType   string // "movie" | "tv" | "both"
	action      string // "score" | "penalty" | "block"
	score       int    // used when action=="score" (may be negative)
	penalty     int    // used when action=="penalty"
	enabled     bool
}

// buildUnifiedRules merges custom formats (action=score) and block rules into a
// single ordered slice. Custom formats come first; block rules follow.
func buildUnifiedRules(customFormats []CustomFormat, blockRules []BlockRule) []unifiedRule {
	out := make([]unifiedRule, 0, len(customFormats)+len(blockRules))
	for _, cf := range customFormats {
		out = append(out, unifiedRule{
			name:        cf.Name,
			patternType: "regex",
			pattern:     cf.Pattern,
			mediaType:   "both",
			action:      "score",
			score:       cf.Score,
			enabled:     cf.Enabled,
		})
	}
	for _, br := range blockRules {
		action := br.Action
		if action == "" {
			action = "block"
		}
		out = append(out, unifiedRule{
			id:          br.ID,
			patternType: br.Type,
			pattern:     br.Pattern,
			mediaType:   br.MediaType,
			action:      action,
			penalty:     br.ScorePenalty,
			enabled:     br.Enabled,
		})
	}
	return out
}

// Preferences is the quality-profile configuration that drives scoring and
// filtering in ScoreWithPreferences: ordered allow-lists (best first) for
// resolution/source/codec/language/audio/HDR, size limits, and the custom
// formats and block rules layered on top of the base score.
type Preferences struct {
	Resolutions     []string
	Sources         []string
	Codecs          []string
	Languages       []string
	AudioFormats    []string
	HdrFormats      []string
	ExcludePatterns []string
	PreferProper    bool
	PreferRepack    bool
	RejectCam       bool
	MinMBPerMinute  int
	MaxMBPerMinute  int
	// TierMBPerMinuteLimits maps a resolution string (e.g. "1080p") to [minMB/min, maxMB/min].
	// Zero values in either slot mean "no limit for that bound".
	// Applied only when Requirements.RuntimeMinutes > 0.
	TierMBPerMinuteLimits map[string][2]int
	// MinimumAgeHours: reject candidates posted fewer than N hours ago.
	MinimumAgeHours int
	// CutoffResolution: once the grabbed release meets this resolution or better,
	// the item is considered "at cutoff" and won't be upgraded further.
	// Used by the upgrade scheduler to skip items already at quality cutoff.
	CutoffResolution string
	// MinimumUpgradeCustomFormatScore requires an upgrade candidate to improve the
	// custom-format subtotal by at least this amount versus the current release.
	MinimumUpgradeCustomFormatScore int
	// CustomFormats: user-defined scoring rules applied on top of base score.
	CustomFormats []CustomFormat
	// BlockRules: release filter rules. Block action rejects; penalty action subtracts score.
	BlockRules []BlockRule
}

// Result is the outcome of scoring a single Candidate: either a numeric
// Score (higher is better) with an explanation trail, or a Rejected verdict
// with a stable RejectReason used elsewhere for blocklisting/failure
// classification (see internal/policy.Classify).
type Result struct {
	Score                 int
	CustomFormatScore     int
	Explanations          []string
	CompatibilityWarnings []string
	Rejected              bool
	RejectReason          string
}

// ── Scoring entry points ─────────────────────────────────────────────────────

// Score scores candidate against required using zero-value Preferences
// (built-in scoring tiers only, no profile-specific allow-lists, custom
// formats, or block rules). Most callers should use ScoreWithPreferences.
func Score(candidate Candidate, required Requirements) Result {
	return ScoreWithPreferences(candidate, required, Preferences{RejectCam: true})
}

// ScoreWithPreferences evaluates a single release candidate against the
// requested media (Requirements) and the active quality profile (Preferences),
// returning either a hard rejection or an additive score.
//
// Checks run in a fixed order, each short-circuiting on the first match:
// title (unless TrustSource and the title is unstructured/obfuscated) →
// minimum age → exclude patterns → hard content rejections (CAM/TS/BR-DISK/
// hardsub) → resolution allow-list → size limits → language → year/episode
// match. Only candidates that pass every rejection reach additive scoring for
// resolution, source, codec, language, audio, HDR, proper/repack, indexer
// signals, community grabs, and finally custom formats / block rules.
//
// Many of these checks encode lessons from specific production
// mismatches (wrong show, wrong spinoff, wrong resolution actually
// selected) rather than being obvious from the domain alone — see the
// inline comments on containsNormalized, titlesWordMatch, and the
// resolution allow-list block below for the incidents that shaped them
// before changing this ordering or any individual rule.
func ScoreWithPreferences(candidate Candidate, required Requirements, prefs Preferences) Result {
	explanations := []string{}
	addExplanation := func(format string, args ...any) {
		explanations = append(explanations, fmt.Sprintf(format, args...))
	}
	titleLower := strings.ToLower(candidate.Title)
	requiredLower := strings.ToLower(required.Title)

	// Apply title check when NOT trusting the source, OR when the release title
	// is structured (has year/season/resolution markers). Structured titles are
	// readable — a wrong show name (e.g. "Reno 911" returned for a "9-1-1"
	// TVDB-ID query) must be rejected even if the indexer said it was correct.
	// Obfuscated NZB subjects (no markers) still bypass the check when
	// TrustSource=true, because their filename conveys nothing about the content.
	if !required.TrustSource || reStructuredRelease.MatchString(candidate.Title) {
		matched := containsNormalized(titleLower, requiredLower)
		for i := 0; i < len(required.AlternateTitles) && !matched; i++ {
			matched = containsNormalized(titleLower, strings.ToLower(required.AlternateTitles[i]))
		}
		if !matched {
			return Result{Rejected: true, RejectReason: "wrong_title", Explanations: []string{"Rejected: title did not match the requested title."}}
		}
	}

	// ── Minimum age ─────────────────────────────────────────────────────────
	if prefs.MinimumAgeHours > 0 && !candidate.UploadedAt.IsZero() {
		if time.Since(candidate.UploadedAt) < time.Duration(prefs.MinimumAgeHours)*time.Hour {
			return Result{Rejected: true, RejectReason: "too_new", Explanations: []string{fmt.Sprintf("Rejected: upload is newer than the minimum age of %dh.", prefs.MinimumAgeHours)}}
		}
	}

	// ── Posted before the content existed ─────────────────────────────────
	if !required.PostedNotBefore.IsZero() && !candidate.UploadedAt.IsZero() && candidate.UploadedAt.Before(required.PostedNotBefore) {
		return Result{Rejected: true, RejectReason: "posted_before_release", Explanations: []string{fmt.Sprintf("Rejected: posted %s, long before the requested content was released.", candidate.UploadedAt.Format("2006-01-02"))}}
	}

	// ── Exclude patterns ────────────────────────────────────────────────────
	for _, re := range compilePatterns(prefs.ExcludePatterns) {
		if re.MatchString(candidate.Title) {
			return Result{Rejected: true, RejectReason: "excluded_pattern", Explanations: []string{"Rejected: matched an excluded profile pattern."}}
		}
	}

	// ── Hard rejections ──────────────────────────────────────────────────────

	// CAM/TS/Screener — Radarr QualityParser extended set. Gated on
	// prefs.RejectCam: the field has existed on Preferences/QualityProfile
	// (and a real UI checkbox, default true) since profile_repository.go's
	// reject_cam column, but this rejection previously fired unconditionally
	// regardless of its value -- so unchecking it in Settings had zero
	// effect. Defaulting true everywhere it's constructed preserves prior
	// behavior for every profile that never touched the checkbox.
	if prefs.RejectCam && hasRejectedSource(titleLower) {
		return Result{Rejected: true, RejectReason: "bad_source", Explanations: []string{"Rejected: low-quality source such as CAM/TS/Screener was detected."}}
	}
	// Unencoded Blu-ray disc (BD-ISO, BDMV, COMPLETE.BLURAY) — always reject
	if reBRDisk.MatchString(candidate.Title) {
		return Result{Rejected: true, RejectReason: "br_disk", Explanations: []string{"Rejected: raw Blu-ray disc content was detected."}}
	}
	// Hardcoded/burned subs
	if reHardSubs.MatchString(candidate.Title) {
		return Result{Rejected: true, RejectReason: "hardsub", Explanations: []string{"Rejected: hardcoded subtitles were detected."}}
	}
	// Resolution allow-list: a profile's Resolutions field is presented to
	// users as which resolutions are allowed (e.g. "HD - 720p/1080p"), so it
	// must behave like one. Previously an unlisted resolution only took a
	// -120 scoring penalty (see scoreResolution/scoreByPreference) rather
	// than being rejected outright, so a 2160p remux with strong HDR/audio/
	// source bonuses elsewhere could still win on total score over a 1080p
	// release despite that penalty -- confirmed in production for a real
	// show whose selected 4K remux couldn't be streamed reliably even though
	// a perfectly good 1080p release was available for the same episode.
	//
	// The guard used to also require candidate.Resolution != "", so any
	// release the parser couldn't tag with a resolution (DVD rips, or any
	// title without a "720p"/"1080p" token) skipped the allow-list entirely
	// and only took the same -120 penalty -- confirmed in production where a
	// DVD5 rip with no resolution token got selected under a profile locked
	// to 720p/1080p only, because every real HD candidate for that movie
	// failed for unrelated reasons and the undetected-resolution rip was
	// never actually disqualified. An undetected resolution must now be
	// rejected outright exactly like a detected-but-unlisted one.
	if len(prefs.Resolutions) > 0 {
		allowed := false
		for _, r := range prefs.Resolutions {
			if strings.EqualFold(strings.TrimSpace(r), candidate.Resolution) {
				allowed = true
				break
			}
		}
		if !allowed {
			label := candidate.Resolution
			if label == "" {
				label = "undetected"
			}
			return Result{Rejected: true, RejectReason: "resolution_not_allowed", Explanations: []string{fmt.Sprintf("Rejected: resolution %s is not in the profile's allowed resolutions.", label)}}
		}
	}
	if sizeReject := rejectBySize(candidate, prefs, required.RuntimeMinutes); sizeReject != "" {
		return Result{Rejected: true, RejectReason: sizeReject, Explanations: []string{"Rejected: size was outside configured MB/min limits."}}
	}
	if rejectLanguageMismatch(candidate.Language, prefs) {
		return Result{Rejected: true, RejectReason: "wrong_language", Explanations: []string{"Rejected: detected language did not match the profile language preferences."}}
	}

	// ── Year / episode match ─────────────────────────────────────────────────

	score := 0
	switch required.MediaType {
	case "movie":
		switch matchYear(titleLower, required.Year) {
		case yearMismatch:
			return Result{Rejected: true, RejectReason: "wrong_year", Explanations: []string{"Rejected: release year did not match the requested year."}}
		case yearExact:
			score += 90
			addExplanation("Exact year match (+90)")
		}
	case "tv":
		// Whole-show/season-pack searches (isWholeShowRequest) have no
		// SeasonNumber/EpisodeNumber to cross-check, so year is the only
		// available signal to reject a same-titled but different show --
		// confirmed live (2026-07-21): a bare title-only search for "ONE
		// PIECE" (tmdb_id 111110, first_air_date 2023) matched and downloaded
		// "One Piece (1999) S19E86", the unrelated classic anime, because
		// this MediaType had no case here at all and fell through with zero
		// validation. Hard-reject like "movie" rather than the soft penalty
		// "episode" uses, since here nothing else can catch the mismatch.
		switch matchYear(titleLower, required.Year) {
		case yearMismatch:
			return Result{Rejected: true, RejectReason: "wrong_year", Explanations: []string{"Rejected: release year did not match the show's first-air-date year."}}
		case yearExact:
			score += 90
			addExplanation("Exact year match (+90)")
		}
	case "episode":
		switch matchEpisode(titleLower, required.SeasonNumber, required.EpisodeNumber) {
		case episodeMismatch:
			return Result{Rejected: true, RejectReason: "wrong_episode", Explanations: []string{"Rejected: season/episode did not match the requested episode."}}
		case episodeWrongSeason:
			return Result{Rejected: true, RejectReason: "wrong_season", Explanations: []string{"Rejected: release names a different season than the one requested."}}
		case episodeExact:
			score += 350
			addExplanation("Exact episode match (+350)")
		case episodeSeasonPack:
			score += 120
			addExplanation("Season pack match (+120)")
		}
		// A year mismatch here used to be only a -40 soft penalty (easily
		// outweighed by quality scoring), on the assumption that a wrong
		// show would also fail the season/episode check above. Confirmed
		// live (2026-07-28) that assumption doesn't hold: a completely
		// different, same-titled production (the 1999 "One Piece" anime,
		// vs. the requested 2023 live-action show) can coincidentally share
		// both the title AND the season/episode numbering (its own S03E01
		// vs. the live-action show's own S03E01), so episodeExact matched
		// and the -40 penalty wasn't nearly enough to stop it from being
		// selected. Hard-reject like "movie"/"tv" now that there's a
		// concrete case where nothing else catches the mismatch either.
		//
		// Checked against Year (the show's first-air-date year) OR
		// EpisodeYear (this specific episode's own air-date year) --
		// accepting either. A long-running show's later seasons legitimately
		// air, and get release-tagged, years after the show's own debut
		// (e.g. "Bones.S02E01.2006" for a show that debuted in 2005): that
		// is a real release convention, not a wrong-show signal, and must
		// not hard-reject just because it embeds a season's air year rather
		// than the show's.
		yearResult := matchYear(titleLower, required.Year)
		if yearResult == yearMismatch && required.EpisodeYear > 0 && required.EpisodeYear != required.Year {
			if matchYear(titleLower, required.EpisodeYear) == yearExact {
				yearResult = yearExact
			}
		}
		switch yearResult {
		case yearMismatch:
			return Result{Rejected: true, RejectReason: "wrong_year", Explanations: []string{"Rejected: release year did not match the show's first-air-date year or this episode's own air year."}}
		case yearExact:
			score += 30
			addExplanation("Year matched show/episode metadata (+30)")
		}
	}

	// ── Quality scoring ──────────────────────────────────────────────────────

	if points := scoreResolution(candidate.Resolution, prefs); points != 0 {
		score += points
		addExplanation("Resolution %s (%+d)", candidate.Resolution, points)
	}
	if points := scoreSourceField(candidate.Source, titleLower, prefs); points != 0 {
		score += points
		label := candidate.Source
		if strings.TrimSpace(label) == "" {
			label = "detected source"
		}
		addExplanation("Source %s (%+d)", label, points)
	}
	if points := scoreCodec(candidate.Codec, prefs); points != 0 {
		score += points
		addExplanation("Codec %s (%+d)", candidate.Codec, points)
	}
	if points := scoreLanguage(candidate.Language, prefs); points != 0 {
		score += points
		addExplanation("Language %s (%+d)", candidate.Language, points)
	}

	audio := ParseAudioFormat(candidate.Title)
	if points := scoreAudio(audio, prefs); points != 0 {
		score += points
		addExplanation("Audio %s (%+d)", audio, points)
	}

	hdr := ParseHDRFormat(candidate.Title)
	if points := scoreHDR(hdr, prefs); points != 0 {
		score += points
		addExplanation("HDR %s (%+d)", hdr, points)
	}

	// ── Release quality signals ───────────────────────────────────────────────

	// Remux — Radarr pattern: BD.Remux, UHD.Remux, Hybrid-Remux
	if reRemux.MatchString(candidate.Title) {
		score += 40
		addExplanation("Remux detected (+40)")
	}

	// Proper/Repack — Radarr uses \bproper\b, \brepack\d?\b, \brerip\d?\b
	isProper := reProper.MatchString(candidate.Title)
	isRepack := reRepack.MatchString(candidate.Title)
	isReal := reReal.MatchString(candidate.Title)
	if (isProper || isReal) && prefs.PreferProper {
		score += 80
		addExplanation("Preferred proper/real release (+80)")
	} else if isProper || isReal {
		score += 40
		addExplanation("Proper/real release (+40)")
	}
	if isRepack && prefs.PreferRepack {
		score += 60
		addExplanation("Preferred repack release (+60)")
	} else if isRepack {
		score += 20
		addExplanation("Repack release (+20)")
	}

	if candidate.Indexer != "" {
		score += 75
		addExplanation("Named indexer bonus (+75)")
	}
	if candidate.ReleaseGroup != "" {
		score += 50
		addExplanation("Release group detected (+50)")
	}

	// Upload recency — trash-guides: prefer recent uploads
	if candidate.UploadedAt.After(time.Now().Add(-30 * 24 * time.Hour)) {
		score += 25
		addExplanation("Recent upload bonus (+25)")
	}

	// Indexer priority from NZBHydra2's per-indexer "Priority" setting. Lower
	// number means higher priority (same convention as Sonarr/Radarr indexer
	// priority) -- so a lower value must add MORE to the score, hence the
	// negation. Acts as a tiebreaker between otherwise equal candidates from
	// different indexers.
	if candidate.IndexerScore != 0 {
		points := -candidate.IndexerScore * 10
		score += points
		addExplanation("Indexer priority %d (%+d)", candidate.IndexerScore, points)
	}

	// Per-indexer policy modifier configured by the operator in Settings → Indexers.
	if candidate.IndexerPolicyScore != 0 {
		score += candidate.IndexerPolicyScore
		addExplanation("Indexer policy %s (%+d)", candidate.Indexer, candidate.IndexerPolicyScore)
	}

	// Community grab count — proxy for a release actually being complete and
	// working. Capped at 50 points so it doesn't overpower quality signals.
	if candidate.Grabs > 0 {
		grabBonus := candidate.Grabs / 10
		if grabBonus > 50 {
			grabBonus = 50
		}
		score += grabBonus
		addExplanation("Community grab count bonus (%+d)", grabBonus)
	}

	// Sample penalty — word-boundary aware
	if reSample.MatchString(candidate.Title) {
		score -= 150
		addExplanation("Sample content penalty (-150)")
	}

	// Failure penalties
	if candidate.Degraded {
		score -= 300
		addExplanation("Degraded candidate penalty (-300)")
	} else if candidate.FailureCount >= maxCandidateFailuresBeforeExclude {
		score -= 50000 // effectively excluded
		addExplanation("Heavy prior failure penalty (-50000)")
	}

	// ── Custom formats + release block rules (unified evaluation pass) ──────────
	customFormatScore := 0
	if len(prefs.CustomFormats)+len(prefs.BlockRules) > 0 {
		effectiveMediaType := required.MediaType
		if effectiveMediaType == "episode" {
			effectiveMediaType = "tv"
		}
		candidateTitleLower := strings.ToLower(candidate.Title)
		releaseGroup := candidate.ReleaseGroup
		if releaseGroup == "" {
			releaseGroup = ParseReleaseGroup(candidate.Title)
		}
		releaseGroupLower := strings.ToLower(releaseGroup)

		for _, rule := range buildUnifiedRules(prefs.CustomFormats, prefs.BlockRules) {
			if !rule.enabled {
				continue
			}
			// Media-type filter applies to block rules; scoring rules always apply.
			if rule.mediaType != "both" && rule.mediaType != effectiveMediaType {
				continue
			}
			switch rule.action {
			case "score":
				if rule.pattern == "" {
					continue
				}
				re, err := compileRegexCached(rule.pattern)
				if err != nil {
					continue
				}
				if re.MatchString(candidate.Title) {
					score += rule.score
					customFormatScore += rule.score
					addExplanation("Custom format %s (%+d)", rule.name, rule.score)
				}
			case "penalty":
				br := BlockRule{ID: rule.id, Type: rule.patternType, Pattern: rule.pattern,
					MediaType: rule.mediaType, Action: rule.action, ScorePenalty: rule.penalty, Enabled: rule.enabled}
				if matchBlockRule(br, candidateTitleLower, releaseGroupLower) {
					score -= rule.penalty
					addExplanation("Release rule penalty %s:%s (-%d)", rule.patternType, rule.pattern, rule.penalty)
				}
			case "block":
				br := BlockRule{ID: rule.id, Type: rule.patternType, Pattern: rule.pattern,
					MediaType: rule.mediaType, Action: rule.action, Enabled: rule.enabled}
				if matchBlockRule(br, candidateTitleLower, releaseGroupLower) {
					explanations = append(explanations, fmt.Sprintf("Rejected by release rule %s:%s", rule.patternType, rule.pattern))
					return Result{Rejected: true, RejectReason: "blocklist:" + rule.patternType + ":" + rule.pattern, Explanations: explanations}
				}
			}
		}
	}

	if len(explanations) == 0 {
		explanations = append(explanations, "No special ranking adjustments were applied beyond the baseline candidate checks.")
	}
	return Result{
		Score:                 score,
		CustomFormatScore:     customFormatScore,
		Explanations:          explanations,
		CompatibilityWarnings: compatibilityWarnings(candidate),
	}
}

// compatibilityWarnings returns a list of informational strings for formats
// that may require transcoding or specific hardware in Plex/Jellyfin.
// These do not affect the score; they are surfaced as UI badges.
func compatibilityWarnings(candidate Candidate) []string {
	var out []string
	hdr := ParseHDRFormat(candidate.Title)
	if hdr == "DV" {
		out = append(out, "Dolby Vision — requires DV-capable client or will transcode")
	}
	audio := ParseAudioFormat(candidate.Title)
	if audio == "Atmos" || audio == "TrueHD" {
		out = append(out, "TrueHD/Atmos — requires passthrough or will transcode to lossy")
	}
	codec := strings.ToLower(candidate.Codec)
	if strings.Contains(codec, "av1") {
		out = append(out, "AV1 — limited hardware decode support on older devices")
	}
	return out
}

// ParseReleaseGroup extracts the release group from a release title using scene convention:
// the group is the text after the last "-" separator, excluding file extensions.
// Returns an empty string when no group can be parsed.
func ParseReleaseGroup(title string) string {
	name := title
	// Strip common media/archive extensions.
	for _, ext := range []string{".nzb", ".mkv", ".mp4", ".avi", ".ts", ".m2ts", ".m4v", ".mov", ".webm", ".wmv"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	idx := strings.LastIndex(name, "-")
	if idx < 0 || idx == len(name)-1 {
		return ""
	}
	group := name[idx+1:]
	// Groups never contain spaces or dots in standard scene naming.
	if strings.ContainsAny(group, " \t\n.") {
		return ""
	}
	return group
}

// matchBlockRule returns true when the given rule matches the (already lower-cased) title/group.
func matchBlockRule(rule BlockRule, titleLower, releaseGroupLower string) bool {
	switch rule.Type {
	case "release_group":
		patternLower := strings.ToLower(rule.Pattern)
		if releaseGroupLower != "" {
			return releaseGroupLower == patternLower
		}
		// Fallback: search whole title when group cannot be parsed.
		return strings.Contains(titleLower, patternLower)
	case "title_pattern":
		patternLower := strings.ToLower(rule.Pattern)
		// Also check with dots normalised to spaces to match scene notation
		// (e.g. pattern "AI Upscale" matches title "...ai.upscale-GROUP").
		normalised := strings.ReplaceAll(titleLower, ".", " ")
		return strings.Contains(titleLower, patternLower) || strings.Contains(normalised, patternLower)
	case "regex":
		if re, err := compileRegexCached("(?i)" + rule.Pattern); err == nil {
			return re.MatchString(titleLower)
		}
	case "missing_release_group":
		return releaseGroupLower == ""
	}
	return false
}

// BlockTestMatch is one matched rule in a TestBlockRules result.
type BlockTestMatch struct {
	RuleID  int64  `json:"ruleId"`
	Type    string `json:"type"`
	Pattern string `json:"pattern"`
	Action  string `json:"action"`
	Reason  string `json:"reason"`
}

// BlockTestResult is returned by TestBlockRules for debugging/API use.
type BlockTestResult struct {
	Allowed      bool             `json:"allowed"`
	Blocked      bool             `json:"blocked"`
	ScorePenalty int              `json:"scorePenalty"`
	MatchedRules []BlockTestMatch `json:"matchedRules"`
}

// TestBlockRules evaluates a release title against a set of rules and returns
// a detailed filter result. Used by the /api/release-block-rules/test endpoint.
func TestBlockRules(rules []BlockRule, title, mediaType string) BlockTestResult {
	titleLower := strings.ToLower(title)
	releaseGroup := ParseReleaseGroup(title)
	releaseGroupLower := strings.ToLower(releaseGroup)

	effectiveMediaType := mediaType
	if effectiveMediaType == "episode" {
		effectiveMediaType = "tv"
	}

	var result BlockTestResult
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if rule.MediaType != "both" && rule.MediaType != effectiveMediaType {
			continue
		}
		if !matchBlockRule(rule, titleLower, releaseGroupLower) {
			continue
		}
		match := BlockTestMatch{
			RuleID:  rule.ID,
			Type:    rule.Type,
			Pattern: rule.Pattern,
			Action:  rule.Action,
			Reason:  fmt.Sprintf("%s matched %q", rule.Type, rule.Pattern),
		}
		result.MatchedRules = append(result.MatchedRules, match)
		if rule.Action == "block" {
			result.Blocked = true
		} else {
			result.ScorePenalty += rule.ScorePenalty
		}
	}
	result.Allowed = !result.Blocked
	return result
}

// ── Source scoring (field + title parsing) ───────────────────────────────────

// scoreSourceField checks the candidate.Source field first (indexer-populated),
// then falls back to parsing the release title for streaming-service prefixes
// (AMZN.WEB-DL, NF.WEB-DL etc.) — a gap Radarr covers via custom formats.
func scoreSourceField(source, titleLower string, prefs Preferences) int {
	effective := strings.ToLower(strings.TrimSpace(source))

	// If source is blank or generic, try to detect streaming WEB-DL from title
	if effective == "" || effective == "unknown" {
		if reStreamingService.MatchString(titleLower) {
			effective = "web-dl" // treat AMZN/NF/etc. as WEB-DL
		}
	}

	if score, ok := scoreByPreference(effective, prefs.Sources, 300, 40); ok {
		return score
	}
	switch effective {
	case "web-dl", "webrip":
		return 250
	case "bluray":
		return 225
	case "remux":
		return 210
	case "hdtv":
		return 80
	default:
		return 0
	}
}

// ── Size / resolution / codec / language ────────────────────────────────────

// rejectBySize checks candidate's size against profile-level MB/min bounds
// and, when set, the per-resolution TierMBPerMinuteLimits override. Both
// bound types are skipped when runtimeMinutes is unknown (<=0), since a
// MB/min check is meaningless without a duration to compare against.
func rejectBySize(candidate Candidate, prefs Preferences, runtimeMinutes int) string {
	if candidate.SizeBytes <= 0 {
		return ""
	}
	sizeMB := int(candidate.SizeBytes / (1024 * 1024))
	// Profile-level and tier limits are MB/min; skip if runtime unknown.
	if runtimeMinutes <= 0 {
		return ""
	}

	// A per-resolution tier limit, when one exists for this candidate, is
	// authoritative for it -- it must NOT also be ANDed with the profile's
	// single global bound. The global bound is sized for whatever one
	// resolution the operator had in mind (e.g. ~155 MB/min for 1080p); a
	// 2160p release legitimately needs a much higher MB/min floor/ceiling,
	// and a plain remux needs a far higher one still (see below) -- checking
	// those against the 1080p-sized global bound first hard-rejected
	// perfectly valid releases of every OTHER resolution/tier before the
	// correct tier-specific bound was ever consulted. The global bound is
	// now only a fallback for a resolution with no tier entry of its own.
	if len(prefs.TierMBPerMinuteLimits) > 0 && candidate.Resolution != "" {
		// Remux gets its own, much larger size bucket (quality_definitions
		// stores e.g. 1080p Remux's max as ~1000 MB/min vs ~130-155 for
		// WEB-DL/BluRay at the same resolution -- a lossless remux is
		// legitimately many times bigger for the same runtime). Without
		// this, a real 1080p/2160p remux was checked against the plain
		// resolution bucket's much tighter max and hard-rejected as
		// too_large. Falls back to the plain resolution key when no
		// remux-specific tier exists (e.g. an older DB before this key was
		// added), preserving prior behavior exactly.
		key := candidate.Resolution
		if reRemux.MatchString(candidate.Title) {
			if _, ok := prefs.TierMBPerMinuteLimits[candidate.Resolution+"-remux"]; ok {
				key = candidate.Resolution + "-remux"
			}
		}
		if lim, ok := prefs.TierMBPerMinuteLimits[key]; ok {
			if lim[0] > 0 && sizeMB < lim[0]*runtimeMinutes {
				return "too_small"
			}
			if lim[1] > 0 && sizeMB > lim[1]*runtimeMinutes {
				return "too_large"
			}
			return ""
		}
	}

	if prefs.MinMBPerMinute > 0 && sizeMB < prefs.MinMBPerMinute*runtimeMinutes {
		return "too_small"
	}
	if prefs.MaxMBPerMinute > 0 && sizeMB > prefs.MaxMBPerMinute*runtimeMinutes {
		return "too_large"
	}
	return ""
}

// ResolutionRank orders common resolution labels from lowest to highest
// quality, for cutoff-style comparisons (Requirements/Preferences'
// CutoffResolution: "once the grabbed release meets this resolution or
// better, the item is considered at cutoff and won't be upgraded further").
// Unrecognized or blank labels rank lowest (0), so an item with an
// undetected current resolution is never treated as already having met a
// cutoff it can't actually be confirmed to meet.
func ResolutionRank(resolution string) int {
	switch strings.ToLower(strings.TrimSpace(resolution)) {
	case "480p":
		return 1
	case "576p":
		return 2
	case "720p":
		return 3
	case "1080p":
		return 4
	case "2160p", "4k":
		return 5
	default:
		return 0
	}
}

// scoreResolution scores resolution via the profile's Resolutions allow-list
// (scoreByPreference) when set, otherwise falls back to a built-in tier.
func scoreResolution(resolution string, prefs Preferences) int {
	if score, ok := scoreByPreference(resolution, prefs.Resolutions, 500, 75); ok {
		return score
	}
	switch resolution {
	case "2160p":
		return 450
	case "1080p":
		return 400
	case "720p":
		return 250
	default:
		return 0
	}
}

// scoreCodec scores codec via the profile's Codecs allow-list
// (scoreByPreference) when set, otherwise falls back to a built-in tier.
func scoreCodec(codec string, prefs Preferences) int {
	if score, ok := scoreByPreference(codec, prefs.Codecs, 180, 30); ok {
		return score
	}
	switch strings.ToLower(codec) {
	case "h265", "x265":
		return 150
	case "av1":
		// Below x265: efficient and improving fast, but as of this writing
		// encoder maturity/hardware playback support lag x265's, matching
		// current community (TRaSH Guides) consensus. Previously fell to the
		// same 0 as a fully unrecognized codec, scoring identically to a
		// release with no codec information at all.
		return 130
	case "h264", "x264":
		return 120
	default:
		return 0
	}
}

// scoreLanguage scores language via the profile's Languages allow-list
// (scoreByPreference) when set, otherwise falls back to a built-in tier that
// favors Dutch and English and penalizes anything else (an unrecognized
// language is more likely wrong-language content than one worth keeping).
func scoreLanguage(language string, prefs Preferences) int {
	if score, ok := scoreByPreference(language, prefs.Languages, 120, 20); ok {
		return score
	}
	switch strings.ToLower(language) {
	case "nl":
		return 100
	case "en":
		return 90
	case "multi":
		return 40
	case "unknown":
		return 10
	default:
		return -80
	}
}

// rejectLanguageMismatch reports whether a candidate's detected language
// should hard-reject it under prefs.Languages. An empty profile Languages
// list means no language restriction. "", "unknown", and "multi" are never
// rejected since the language couldn't be reliably detected or the release
// plausibly contains the preferred language as one of several tracks.
func rejectLanguageMismatch(language string, prefs Preferences) bool {
	if len(prefs.Languages) == 0 {
		return false
	}
	normalized := strings.ToLower(strings.TrimSpace(language))
	switch normalized {
	case "", "unknown", "multi":
		return false
	}
	for _, preferred := range prefs.Languages {
		if strings.EqualFold(strings.TrimSpace(preferred), normalized) {
			return false
		}
	}
	return true
}

// scoreByPreference scores value by its position in ordered, a user-configured
// best-to-worst allow-list (e.g. Preferences.Resolutions): the first entry
// scores base, each subsequent entry scores step less, floored at step so a
// listed-but-low-priority value is never scored as low as an unlisted one.
// When ordered is empty, (0, false) tells the caller to fall back to the
// built-in default tier for that field. When ordered is non-empty but value
// isn't in it, (-120, true) is returned: a value the profile doesn't
// recognize is penalized rather than scored by the built-in tier, since an
// explicit allow-list implies everything else is undesired.
func scoreByPreference(value string, ordered []string, base int, step int) (int, bool) {
	if len(ordered) == 0 {
		return 0, false
	}
	normalizedValue := strings.ToLower(strings.TrimSpace(value))
	for idx, item := range ordered {
		if strings.EqualFold(strings.TrimSpace(item), normalizedValue) {
			score := base - (idx * step)
			if score < step {
				score = step
			}
			return score, true
		}
	}
	return -120, true
}

// ── CAM/TS/Screener rejection ────────────────────────────────────────────────

// hasRejectedSource matches all CAM/TS/Screener variants from Radarr's
// QualityParser, including separator-required tokens like "TS." and "HD-TS".
func hasRejectedSource(title string) bool {
	// Normalise-and-space approach for tokens that appear as whole words
	normalized := " " + normalizeText(title) + " "
	wordTokens := []string{
		" cam ", " camrip ", " hdcam ", " hqcam ", " newcam ",
		" telesync ", " ts ", " tscam ",
		" telecine ", " tc ", " hdtc ",
		" workprint ", " wp ",
		" screener ", " scr ", " dvdscr ", " dvdscreener ",
		" pdvd ",
	}
	for _, tok := range wordTokens {
		if strings.Contains(normalized, tok) {
			return true
		}
	}
	// Separator-required raw-title check (not normalised, to catch "HD-TS", "TS.1080p")
	rawLower := strings.ToLower(title)
	separatorTokens := []string{
		"hd-ts", "hdts", "hd-cam", "hdcamrip",
		"hd-tc",
		"tsrip", "hdtsrip",
	}
	for _, tok := range separatorTokens {
		if strings.Contains(rawLower, tok) {
			return true
		}
	}
	return false
}

// ── Year / episode matching ──────────────────────────────────────────────────

type yearMatch int

const (
	yearUnknown yearMatch = iota
	yearExact
	yearMismatch
)

type episodeMatch int

const (
	episodeUnknown episodeMatch = iota
	episodeExact
	episodeSeasonPack
	episodeMismatch
	episodeWrongSeason
)

// containsNormalized checks whether the required title words appear at the
// start of the candidate title words (within 1-word franchise-prefix tolerance).
// Word-prefix matching prevents substring false positives like "Lost" matching
// "Secrets.of.The.Lost.Liners", while still allowing "DCs.Legends.of.Tomorrow"
// to match "DC's Legends of Tomorrow" (one franchise-prefix word difference).
// Leading articles ("the", "a", "an") are stripped and retried from both sides.
func containsNormalized(title, required string) bool {
	cWords := mergeApostropheSTokens(strings.Fields(normalizeText(title)))
	rWords := mergeApostropheSTokens(strings.Fields(normalizeText(required)))
	if titlesWordMatch(cWords, rWords) {
		return true
	}
	// Strip leading article from candidate and retry
	if len(cWords) > 0 && isLeadingArticle(cWords[0]) {
		if titlesWordMatch(cWords[1:], rWords) {
			return true
		}
	}
	// Strip leading article from required title and retry (both with and without candidate article)
	if len(rWords) > 0 && isLeadingArticle(rWords[0]) {
		stripped := rWords[1:]
		if titlesWordMatch(cWords, stripped) {
			return true
		}
		if len(cWords) > 0 && isLeadingArticle(cWords[0]) {
			return titlesWordMatch(cWords[1:], stripped)
		}
	}
	return false
}

// releaseBoundaryToken matches a token that plausibly starts the "release
// info" portion of a title (year, season/episode marker, resolution, or a
// common source/quality/edition tag) as opposed to further title words.
// Sonarr/Radarr avoid the whole class of bug this guards against by
// extracting the *entire* candidate title up to this kind of marker and
// requiring exact (normalized) equality against the target title -- never
// prefix/substring matching. Our matcher is a lighter-weight token-prefix
// design without that infrastructure (no scene-mapping/alternate-title DB),
// so instead of a full rewrite this reuses the same underlying signal: if a
// required title matches a prefix of the candidate's words, whatever token
// comes right after that match must look like a release marker, not more
// plain title words.
var releaseBoundaryToken = regexp.MustCompile(`(?i)^(?:` +
	`(?:19|20)\d{2}` + // year
	`|s\d{1,2}e\d{1,3}` + // SxxExx
	`|\d{1,2}x\d{2}` + // NxNN
	`|s\d{2,3}` + // season pack Sxx
	`|\d{3,4}[pi]` + // resolution
	`|bluray|blu|web|webdl|webrip|hdtv|dvdrip|dvd5|dvd9|dvdr|bdrip|brrip|remux` +
	`|amzn|nf|dsnp|hulu|max|pcok|atvp|sho` +
	`|complete|season|repack\d*|proper|internal|limited|extended|uncut|unrated|hybrid` +
	`)$`)

// titlesWordMatch returns true if rWords appear at the beginning of cWords,
// allowing up to 1 extra prefix word in cWords (e.g. "Marvels" before "Agents").
// That 1-word tolerance is only safe when either the skipped candidate word is
// a grammatical article ("The Lost" vs required "Lost") or the remaining
// contiguous match is long enough (3+ words, e.g. "Marvels Agents of
// S.H.I.E.L.D." vs "Agents of S.H.I.E.L.D.") that a coincidental collision is
// implausible. A short, generic required title (1-2 words) tolerating an
// arbitrary non-article prefix word matches wholly unrelated releases that
// just happen to share that short tail -- confirmed in production where a
// required title of "The Odyssey" wrongly matched both "Ocean Odyssey" and
// "Troy - The Odyssey" (two unrelated titles), and the latter was actually
// selected and symlinked in place of the real movie.
//
// A second, distinct guard checks what follows a match: a required title that
// is an EXACT prefix of the candidate's words (offset 0, always allowed) also
// isn't safe on its own when franchise/spinoff titles share a common prefix --
// confirmed live in production where required title "NCIS" matched release
// titles for "NCIS: New Orleans" (and the same pattern would hit "NCIS: Los
// Angeles", "9-1-1" vs "9-1-1: Nashville"/"Lone Star", "FBI" vs "FBI:
// International"/"Most Wanted", etc., since the spinoff's extra words land
// right after the matched prefix and before the season/episode marker). This
// was silently downloading the wrong show's episode whenever season/episode
// numbers happened to coincide between a base show and any of its spinoffs --
// NCIS: New Orleans alone had dozens of episodes duplicated this way across
// two separate library items each. Requiring the token immediately after any
// matched prefix to be a release marker (not more plain title words) rejects
// the spinoff without needing a scene-mapping/alternate-title database.
func titlesWordMatch(cWords, rWords []string) bool {
	if len(rWords) == 0 {
		return true
	}
	for offset := 0; offset < 2; offset++ {
		if offset+len(rWords) > len(cWords) {
			break
		}
		if offset > 0 && len(rWords) < 3 && !isLeadingArticle(cWords[0]) {
			continue
		}
		ok := true
		for i, rw := range rWords {
			if cWords[offset+i] != rw {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		next := offset + len(rWords)
		if next < len(cWords) && !releaseBoundaryToken.MatchString(cWords[next]) {
			continue
		}
		return true
	}
	return false
}

// mergeApostropheSTokens merges a standalone "s" token into the immediately
// preceding token. Some release groups scene-encode a possessive apostrophe as
// a literal ".s." separator (e.g. "Grey.s.Anatomy.S02E01...-TARDiS"), which
// normalizeText's separator-to-space conversion of "." splits into three
// tokens ("grey","s","anatomy") -- but the same title's apostrophe is deleted
// with no space by normalizeText ("Grey's Anatomy" -> "greys anatomy"), so the
// two encodings never produced the same tokens and titlesWordMatch's exact
// per-token comparison rejected an otherwise-correct match as wrong_title.
// Applied symmetrically to both sides, so unrelated cases where a genuine lone
// "s" token appears from other punctuation (e.g. "S.H.I.E.L.D." splitting to
// "s h i e l d" on both the candidate and required title) still line up.
func mergeApostropheSTokens(words []string) []string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		if w == "s" && len(out) > 0 {
			out[len(out)-1] += "s"
			continue
		}
		out = append(out, w)
	}
	return out
}

func isLeadingArticle(word string) bool {
	return word == "the" || word == "a" || word == "an"
}

func normalizeText(value string) string {
	value = strings.ReplaceAll(value, "’", "") // right single quote
	value = strings.ReplaceAll(value, "‘", "") // left single quote
	value = strings.ReplaceAll(value, "'", "")
	value = strings.ReplaceAll(value, "!", "")
	value = strings.ReplaceAll(value, "?", "")
	value = strings.ReplaceAll(value, " & ", " and ")
	value = strings.ReplaceAll(value, "&", " and ")
	return strings.Join(strings.Fields(strings.ToLower(normalizedTextSeparators.Replace(value))), " ")
}

func matchYear(title string, requiredYear int) yearMatch {
	if requiredYear <= 0 {
		return yearUnknown
	}
	// Scan ALL 4-digit year tokens before declaring a mismatch. Returning
	// mismatch on the first token was wrong for titles that start with a
	// year (e.g. "2001: A Space Odyssey" or "1917"), where the title year
	// would be checked before the release year further in the string.
	//
	// If the only non-matching year token is the first token, it is most
	// likely the movie title itself (e.g. "1917", "2001", "2012") rather than
	// a release year stamp — return unknown rather than hard-reject.
	tokens := strings.Fields(normalizeText(title))
	var nonMatchPositions []int
	for i, token := range tokens {
		if len(token) != 4 {
			continue
		}
		year, err := strconv.Atoi(token)
		if err != nil || year < 1900 || year > 2100 {
			continue
		}
		if year == requiredYear {
			return yearExact
		}
		nonMatchPositions = append(nonMatchPositions, i)
	}
	if len(nonMatchPositions) == 0 {
		return yearUnknown
	}
	if len(nonMatchPositions) == 1 && nonMatchPositions[0] == 0 {
		return yearUnknown
	}
	return yearMismatch
}

func matchEpisode(title string, seasonNumber, episodeNumber int) episodeMatch {
	if seasonNumber <= 0 || episodeNumber <= 0 {
		return episodeUnknown
	}
	title = strings.ToLower(title)
	exactTokens := []string{
		fmt.Sprintf("s%02de%02d", seasonNumber, episodeNumber),
		fmt.Sprintf("%dx%02d", seasonNumber, episodeNumber),
		fmt.Sprintf("%d x %02d", seasonNumber, episodeNumber),
	}
	for _, token := range exactTokens {
		if strings.Contains(title, token) {
			return episodeExact
		}
	}
	seasonTokens := []string{
		fmt.Sprintf("season %d", seasonNumber),
		fmt.Sprintf("s%02d", seasonNumber),
	}
	for _, token := range seasonTokens {
		if strings.Contains(title, token) {
			// Bare season token with no SxxExx following it → season pack.
			if !containsEpisodeToken(title) {
				return episodeSeasonPack
			}
			if strings.Contains(title, "complete") || strings.Contains(title, "pack") {
				return episodeSeasonPack
			}
		}
	}
	if containsEpisodeToken(title) {
		return episodeMismatch
	}
	if matchesSeasonRange(title, seasonNumber) {
		return episodeSeasonPack
	}
	if hasOtherBareSeasonToken(title, seasonNumber) {
		return episodeWrongSeason
	}
	return episodeUnknown
}

// seasonRangePattern matches an explicit multi-season range token (e.g.
// "S01-S05", "S01-05", "Season 1-5") -- the scene convention for a
// complete-series or multi-season pack spanning more than one season.
var seasonRangePattern = regexp.MustCompile(`(?i)\bs(\d{1,2})\s*-\s*s?(\d{1,2})\b|\bseason\s+(\d{1,2})\s*-\s*(\d{1,2})\b`)

// matchesSeasonRange reports whether title names an explicit season RANGE
// (e.g. "S01-S05") that includes seasonNumber -- a legitimate multi-season
// or complete-series pack, not a wrong-season release. Checked before
// hasOtherBareSeasonToken's hard reject.
//
// Confirmed live 2026-08-20: hasOtherBareSeasonToken (added 2026-08-11 for a
// genuinely wrong-season single-season pack) reads bareSeasonTokenPattern's
// individual "sNN" matches with no concept of a range, so a title like
// "Breaking.Bad.S01-S05.1080p.BluRay-GROUP" searched for season 3 matched
// bare tokens "s01" and "s05" (both != 3, since the literal substring "s03"
// never appears) and hard-rejected as wrong-season -- for a legitimate
// 5-season complete-series pack that does contain season 3. Only a search
// for the literal first or last season number printed in the range was ever
// accepted; every middle season was silently, permanently excluded from an
// otherwise perfectly valid candidate.
func matchesSeasonRange(title string, seasonNumber int) bool {
	for _, m := range seasonRangePattern.FindAllStringSubmatch(title, -1) {
		startStr, endStr := m[1], m[2]
		if startStr == "" {
			startStr, endStr = m[3], m[4]
		}
		start, err1 := strconv.Atoi(startStr)
		end, err2 := strconv.Atoi(endStr)
		if err1 != nil || err2 != nil {
			continue
		}
		if start > end {
			start, end = end, start
		}
		if seasonNumber >= start && seasonNumber <= end {
			return true
		}
	}
	return false
}

// bareSeasonTokenPattern matches an explicit season-only token ("s02" or
// "season 2") not immediately followed by more word characters -- so it
// does not match the season half of "s02e01" (no word boundary between the
// season digits and the following "e").
var bareSeasonTokenPattern = regexp.MustCompile(`(?i)\bs(\d{1,2})\b|\bseason\s+(\d{1,2})\b`)

// hasOtherBareSeasonToken reports whether title names an explicit season
// number, via a bare "sNN"/"season N" token with no episode number
// attached, other than seasonNumber -- e.g. a season-2 pack title when
// season 1 was requested. Without this, such a title fell through
// matchEpisode as episodeUnknown (no season/episode signal recognized at
// all, since the season-token loop above only ever looks for the
// REQUESTED season's own token), which neither hard-rejects nor penalizes
// it. Confirmed live (2026-08-11): "Lioness.2023.S02.1080p..." (a season-2
// pack) scored as a good match for a season-1 episode-1 search.
func hasOtherBareSeasonToken(title string, seasonNumber int) bool {
	for _, m := range bareSeasonTokenPattern.FindAllStringSubmatch(title, -1) {
		digits := m[1]
		if digits == "" {
			digits = m[2]
		}
		other, err := strconv.Atoi(digits)
		if err != nil {
			continue
		}
		if other != seasonNumber {
			return true
		}
	}
	return false
}

// episodeTokenPattern matches an SxxExx or NxNN episode marker anywhere in a
// release title. Previously containsEpisodeToken brute-forced this by
// building and checking every combination of season(1-40) x episode(1-99)
// with fmt.Sprintf+strings.Contains — ~7,920 allocations and scans per call,
// called at least once per scored candidate (so once per search result).
var episodeTokenPattern = regexp.MustCompile(`(?i)\bs\d{1,2}e\d{1,3}\b|\b\d{1,2}x\d{2}\b`)

func containsEpisodeToken(title string) bool {
	return episodeTokenPattern.MatchString(title)
}

// ── Audio / HDR parsing (regex-based, Radarr custom-format style) ───────────

// ParseAudioFormat extracts the best audio format using compiled regexes
// matching Radarr's custom-format MediaInfoFormatter patterns.
func ParseAudioFormat(title string) string {
	switch {
	case reTrueHD.MatchString(title):
		if reAtmos.MatchString(title) {
			return "Atmos"
		}
		return "TrueHD"
	case reDTSHD.MatchString(title):
		return "DTS-HD"
	case reDTS.MatchString(title):
		return "DTS"
	case reDD.MatchString(title):
		if reAtmos.MatchString(title) {
			return "Atmos"
		}
		return "DD+"
	case reAC3.MatchString(title):
		return "AC3"
	case reAAC.MatchString(title):
		return "AAC"
	case reFLAC.MatchString(title):
		return "FLAC"
	default:
		return ""
	}
}

// ParseHDRFormat extracts the HDR tier using regex patterns matching
// Radarr/Sonarr custom-format DV/HDR10+/HDR10/HLG specs.
// Priority: DV > HDR10+ > HDR10 > HLG > SDR (trash-guides hierarchy).
func ParseHDRFormat(title string) string {
	switch {
	case reDV.MatchString(title):
		return "DV"
	case reHDR10Plus.MatchString(title):
		return "HDR10+"
	case reHDR10.MatchString(title):
		return "HDR10"
	case reHLG.MatchString(title):
		return "HLG"
	default:
		return "SDR"
	}
}

// scoreAudio scores audio via the profile's AudioFormats allow-list
// (scoreByPreference) when set, otherwise falls back to the built-in
// trash-guides audio priority tier.
func scoreAudio(audio string, prefs Preferences) int {
	if audio == "" {
		return 0
	}
	if score, ok := scoreByPreference(audio, prefs.AudioFormats, 200, 25); ok {
		return score
	}
	// Built-in tier (trash-guides audio priority)
	switch audio {
	case "Atmos":
		return 180
	case "TrueHD":
		return 160
	case "DTS-HD":
		return 140
	case "DTS":
		return 100
	case "DD+":
		return 80
	case "AC3":
		return 60
	case "FLAC":
		return 55
	case "AAC":
		return 40
	default:
		return 0
	}
}

// scoreHDR scores hdr via the profile's HdrFormats allow-list
// (scoreByPreference) when set — including an explicit "SDR" entry, letting a
// profile score the absence of HDR — otherwise falls back to the built-in
// trash-guides HDR tier (DV > HDR10+ > HDR10 > HLG).
func scoreHDR(hdr string, prefs Preferences) int {
	if hdr == "" || hdr == "SDR" {
		if len(prefs.HdrFormats) > 0 {
			if score, ok := scoreByPreference("SDR", prefs.HdrFormats, 160, 20); ok {
				return score
			}
		}
		return 0
	}
	if score, ok := scoreByPreference(hdr, prefs.HdrFormats, 160, 20); ok {
		return score
	}
	// Built-in tier (trash-guides: DV > HDR10+ > HDR10 > HLG)
	switch hdr {
	case "DV":
		return 140
	case "HDR10+":
		return 120
	case "HDR10":
		return 100
	case "HLG":
		return 60
	default:
		return 0
	}
}
