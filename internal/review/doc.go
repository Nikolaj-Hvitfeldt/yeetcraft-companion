// Package review is the companion's local review layer (Phase 5).
//
// It explains why a captured death needs a person (held locally, server
// needs_review, failed upload) and derives local-only hints from the persisted
// cause evidence: an event-level cause confidence (IMPLEMENTATION_PLAN.md §6.6)
// and a conservative possible_yeet suggestion.
//
// Local review is not classification authority. The Yeetcraft website owns
// death / yeet / ignored (Yeetcraft ADR 001). Nothing in this package changes
// what is uploaded: every event goes out as a plain death without a category,
// and its stored causes are sent exactly as detection recorded them.
//
// Persistence of review actions lives in internal/storage; this package holds
// no SQL and no UI code, so it is testable without a database or a GUI.
package review
