// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"strings"
)

// ModelOffering answers the questions the unknown-model redirect asks about a
// requested model name, for ONE API flavor and the capabilities the request
// requires. The sets are deliberately distinct, and confusing them produces a
// wrong redirect.
//
// The decisions flavor stands for two endpoints, so the offering is asked by
// REQUEST flavor (see ModelOfferingFor): openai_decisions for POST
// /v1/decisions and decisions for POST /v1/systemone. Callable then holds only
// the names whose endpoint is served by its own effective mode
// (routing.MappingServesDecisionEndpoint: decisions_mode, systemone_mode); a
// name whose endpoint is disabled stays Existing, the "exists but you cannot
// call it" case, like a name whose messages endpoint is disabled.
//
// Callable is the ACCESS set: what this token can actually route to under its
// real name, i.e. exactly the names a direct request can succeed with. Its
// flavor test is the listing's served rule (routing.MappingServesAPIFlavor:
// the application declares the flavor, and the mapping's effective flavors and
// messages mode admit it: a runtime spec's for an agent-launched mapping with a
// spec row, the application's own otherwise). It applies the same per-token
// reachability the LISTING does (the server allowlist and resource-group
// provisioning of visibleMappingViews), and then splits the two model_settings
// suppression values apart, because only one of them is about access at all:
//
//   - "hidden" (and a rule's HideTarget) is DISPLAY ONLY — the name drops out
//     of the listing and still routes perfectly. It stays in Callable, and an
//     active group stays regardless of the group name's own display visibility.
//     Asking the listing instead would fire the redirect on a request the token
//     was entitled to serve and reroute it away from a working model.
//   - "locked" is a real ACCESS boundary — the name is group-only, and a direct
//     request for it is refused with routing.ErrNoModelRoute (see isLocked). It
//     is therefore NOT callable and comes out. It is still Existing, which is
//     what keeps it the "exists but you cannot call it" case that
//     UnknownModelRedirectBlocked exists to redirect.
//
// A locked model reachable via a group does not sneak back in through the group
// path: the group overlay contributes the GROUP's own name (with its members'
// flavor union), never the member names, so a locked member's own name has only
// the one entry — its own — and that entry is dropped here.
//
// Existing is every name that exists at all for that flavor, deliberately
// WITHOUT the per-token visibility filter and WITHOUT the listing switches —
// only that separation lets the redirect tell "no such model" from "not yours".
// Its flavor test is the served rule's flavor half
// (routing.MappingHasAPIFlavor), for the names and for the group overlay
// alike: a name that fails it does not exist under that flavor, like one whose
// application lacks the flavor. A name whose messages endpoint is disabled
// still exists under anthropic and is not callable there, the same "exists but
// you cannot call it" case as a locked name: the narrow redirect leaves it
// alone, and only UnknownModelRedirectBlocked redirects it. So Callable ⊆
// Existing.
//
// THE LISTING SET IS NOT HERE, on purpose. What a token sees advertised —
// ModelsForFlavor / Models(), which drop the suppressed names and add the
// token's own offered override aliases — is neither a subset nor a superset of
// Callable, and it answers no question the redirect asks: an alias is rewritten
// before routing, so it is not a routable name, and a suppressed name routes
// fine. This type carried an `Offered` field mirroring that listing until it
// was found to have no production reader at all, only per-request cost. The
// listing has one composition (flavorSetsFromViews) and one set of consumers
// (the discovery endpoints), and asking THOSE is how you ask about the listing;
// see the visibility matrix on Service.Models in service.go.
//
// Capable is Callable narrowed to the names that carry EVERY capability the
// request requires, and it answers only the redirect's CANDIDATE question. A
// request that requires a capability (today /v1/images/generations, which
// requires "image", /v1/images/edits, which requires the derived
// "image_edit", /v1/audio/speech, which requires "speech", and
// /v1/audio/transcriptions, which requires "transcription") is refused by
// the capability gate for a model without it,
// so a LastUsedModel or fallback outside Capable would turn a legible "unknown
// model" into a 404 model_not_capable about a model the client never named.
// The flavor cannot answer this: Callable for openai_images holds every name
// the images relay would admit, verdict or not, and Callable for openai_audio
// every name the speech relay would admit. Capable is judged by the
// listing's own image folds (imageFlagsByName, imageEditFlagsByName,
// groupCapabilityFlags), the rules behind ModelDTO.Image and ModelDTO.ImageEdit,
// so a name is a candidate exactly when the portal lists it as generating
// images (or as editable, for an edit); for speech it is judged by
// speechFlagsByName, the rule behind ModelDTO.Speech, so the openai_audio
// flavor is offered ONLY behind a (speech, yes) verdict and a name is a
// candidate exactly when the portal lists it as speech-capable; transcription
// is judged the same way by its twin transcriptionFlagsByName
// (ModelDTO.Transcription, the (transcription, yes) verdict). With no required
// capability Capable is
// Callable itself. A required capability that has no fold makes Capable empty:
// nothing is known to carry it, so nothing is a candidate. The requested-name
// question never asks Capable: a callable name without the capability is the
// client's own model, and its model_not_capable answer names it.
//
// One caller outside the redirect uses Callable: callableModelNames, the
// configuration-time guard for every model-valued token setting — same
// question ("can this name be routed to directly"), same answer.
type ModelOffering struct {
	Callable map[string]struct{} // names this token can actually route to
	Capable  map[string]struct{} // the Callable names carrying every required capability
	Existing map[string]struct{} // names that exist at all for that flavor
}

// applyOverrideAliases overlays a token's override rules onto a flavor set:
// every rule with Offer adds its requested name, inheriting its target's
// flavors; every rule with HideTarget drops the target's own name.
//
// Flavors come from the pre-suppression set on purpose. A target hidden by
// visibility is not listed under its own name but stays callable, and the alias
// is a DIFFERENT name that does not reveal it — so an explicitly offered alias
// is listed even then.
//
// With several rules onto one target, HideTarget from any of them hides it: a
// set switch is an instruction, an unset one merely its absence. Hiding is
// therefore applied after all the adding, never interleaved with it.
//
// CONSEQUENCE of that deferred hide pass, worth naming because it looks like a
// bug until you see it: hiding is by NAME, and an alias name lives in the same
// namespace as a model name. So if one rule OFFERS the alias "A" and another
// rule names "A" as its target with HideTarget set, the second rule wins — "A"
// is added by the first pass and removed by the second, and the token sees
// neither. This is deterministic (map iteration order cannot affect it, which
// is exactly why the hide pass is deferred), it matches "a set switch is an
// instruction", and it is the same outcome an operator would get by hiding a
// real model of that name. It is not silently reordered or half-applied.
//
// This is a LISTING overlay, never an access control: a hidden target stays
// callable under its real name, exactly as before this feature.
func applyOverrideAliases(sets, preSuppress map[string]map[string]struct{}, rules map[string]auth.ModelOverrideRule) {
	if len(rules) == 0 {
		return
	}
	hidden := make(map[string]struct{})
	for name, rule := range rules {
		flavors, ok := preSuppress[rule.To]
		if !ok {
			continue // target does not exist (or is not visible here): an alias would be a dead name
		}
		if rule.Offer {
			// COPIED, not aliased. Assigning preSuppress[rule.To] by reference
			// would make the alias entry and its target the SAME map object —
			// and two aliases onto one target the same object as each other —
			// so any later per-name flavor edit would silently reach names it
			// was never applied to. Nothing mutates these today; a copy costs a
			// few entries per offered alias and removes the hazard instead of
			// leaving a note about it.
			sets[name] = cloneFlavorSet(flavors)
		}
		if rule.HideTarget {
			hidden[rule.To] = struct{}{}
		}
	}
	for name := range hidden {
		delete(sets, name)
	}
}

// cloneFlavorSet returns a copy of one name's flavor set, so an alias entry never
// shares a map object with its target (see applyOverrideAliases).
func cloneFlavorSet(flavors map[string]struct{}) map[string]struct{} {
	copied := make(map[string]struct{}, len(flavors))
	for flavor := range flavors {
		copied[flavor] = struct{}{}
	}
	return copied
}

// applyGeneratedClaudeAliases overlays a token's GENERATED Claude aliases
// (claudeAliasesFromListing) onto a flavor set: each alias id is added with a
// copy of its target's pre-suppression flavors, IN ADDITION to the target, which
// keeps its own entry (unlike an override rule's hide_target, a generated alias
// never hides anything). The derivation already guarantees the target is offered
// to the token and that no alias id is an existing name, so nothing here
// overwrites an entry. Like applyOverrideAliases it is a LISTING overlay, never
// an access control, and it runs only on the usage listings, never on
// ManageModels().
func applyGeneratedClaudeAliases(sets, preSuppress map[string]map[string]struct{}, aliases map[string]claudeAlias) {
	for aliasID, alias := range aliases {
		flavors, ok := preSuppress[alias.OriginalID]
		if !ok {
			continue // the target is not a real name here: an alias would be a dead name
		}
		sets[aliasID] = cloneFlavorSet(flavors)
	}
}

// ModelOfferingFor answers the questions the unknown-model redirect asks: can
// this token route to a name, does the name exist at all, and does it carry
// every capability in required (see ModelOffering.Capable). flavor is the
// request's api flavor, fine or coarse (routing.NormalizeAPIFlavor folds it
// for the flavor sets), and it tells the two decision endpoints apart:
// openai_decisions is POST /v1/decisions and the coarse decisions is POST
// /v1/systemone (decisionEndpointNames narrows Callable to each one's
// mode). Existing
// deliberately ignores per-token visibility and the listing switches — only
// then can the redirect tell "no such model" from "not yours".
//
// ALL OR NOTHING, for the mapping/visibility/group-overlay/capability-row
// reads this function makes directly: on a store error from any of those,
// EVERY set comes back empty, the function never returns a half-built
// answer. A populated Callable beside an empty Existing would tell the
// redirect that every name this token can use is simultaneously unknown, and
// it would redirect all of them — then hand each one a perfectly good
// candidate to go to. Because the caller cannot distinguish a partial result
// from a real one, the only safe partial result is none.
//
// ONE EXCEPTION: the per-application runtime-spec read for a server_agent
// application (RuntimeSpecsByApplication, in runtimeSpecIndexForViews) does
// NOT push this function to the all-or-nothing empty result on failure. It
// degrades PER APPLICATION instead, the way the listing does: Callable and
// Existing read that application's own flavors and messages mode for its
// mappings (fail-open, see perNameFlavors), and Capable drops its mappings
// (fail-closed, the listing's own image fold, see viewServesImages). Every
// other application is unaffected.
// TestModelsImageWithholdsAnAgentModelWhenItsSpecReadFails pins it:
// Callable(openai_images)={agent-image, plain-image}, Capable={plain-image}.
// Failing open is the redirect's safe direction here too: an Existing that
// shrank during a store blip would make it reroute requests for names that
// exist.
//
// The all-or-nothing rule is deliberately NOT the fail-open that the listing
// applies to the same reads. ModelsForFlavor falls back to seedModelNames on a
// store error and modelFlavorSets proceeds without groups or suppression when
// the overlay read fails, because a glitch must never blank the model list a
// user is looking at. Here the failure direction is reversed: empty sets make
// the redirect DECLINE and the client see today's ordinary error, instead of a
// request being sent somewhere unintended. Same store, opposite safe
// direction, on purpose.
//
// The one shared fallback is the unconfigured routing store, where it mirrors
// ModelsForFlavor's seed models so both answers agree with what /v1/models
// actually served.
//
// Cost: one mapping traversal (activeMappingViews), one group-overlay load and
// one runtime-spec read per server_agent application (runtimeSpecIndexForViews,
// over the unfiltered views), all shared between the sets — this sits on the
// per-request path in the redirect and Service caches nothing. A required
// capability adds the image fold's one batch capability read.
func (s *Service) ModelOfferingFor(ctx context.Context, token auth.Token, flavor string, required []string) ModelOffering {
	requestFlavor := flavor
	flavor = routing.NormalizeAPIFlavor(flavor)
	if s.routes == nil {
		return seedModelOffering(flavor, required)
	}
	// One traversal feeds both sets: Existing needs the unfiltered views,
	// Callable the resource-group-filtered ones, and the filter is a pure
	// post-step over the same slice (the identical one visibleMappingViews
	// applies — see filterVisibleMappingViews).
	views, err := s.activeMappingViews(ctx)
	if err != nil {
		return emptyModelOffering()
	}
	visible, err := s.filterVisibleMappingViews(ctx, token, views)
	if err != nil {
		return emptyModelOffering()
	}
	// One overlay load feeds both sides too: its store reads do not depend on
	// the flavor map it is built against, so it is loaded once and built twice.
	// Unlike the listing, an overlay failure is FATAL here — the group NAMES
	// come from it, and an Existing set missing every group would make a
	// perfectly valid group name look unknown to the redirect.
	overlay, err := s.loadGroupOverlayInputs(ctx)
	if err != nil {
		return emptyModelOffering()
	}
	// One runtime-spec read over the UNFILTERED views feeds all three sets: it
	// covers the visible views as well, and Existing reads the rest.
	idx := s.runtimeSpecIndexForViews(ctx, views)
	// Callable comes out of the LISTING's own composition (same function), so the
	// two can never disagree about what this token reaches. It is that
	// composition's OTHER half — the pre-suppression map it already builds for
	// the alias overlay, which is precisely "token-filtered, but before the
	// model_settings hidden/locked names were dropped, and with every active
	// group regardless of its display visibility" — minus the locked names,
	// re-dropped by callableNamesForFlavor. It costs no store read of its own:
	// the composition runs on the views, the spec index and the overlay already
	// loaded above, and the visibility map the locked filter needs is the
	// overlay's own.
	//
	// The finished LISTING that same call also produces is discarded here (`_`):
	// no question this type answers is about the listing, and composing it is
	// how the pre-suppression map comes to exist at all — it is a by-product of
	// one call, not a second computation. Reusing the listing's own composition
	// is what keeps Callable from drifting away from what the token really
	// reaches.
	_, preSuppress := flavorSetsFromViews(visible, idx, &overlay, token)
	callable := callableNamesForFlavor(preSuppress, flavor, overlay.visByLower)
	if flavor == routing.APIFlavorDecisions {
		// The listing's decisions flavor admits a name either decision
		// endpoint serves; Callable is about the one this request asked.
		keepNames(callable, decisionEndpointNames(visible, idx, overlay, requestFlavor, token.DecisionsEmulation))
	}
	existing := existingNamesForFlavor(views, idx, overlay, flavor)
	// Fold in the token's vendor-account models (its principal's own and the shared
	// ones it can route to) under the token-effective
	// prefix (vendorModelFlavorSets → routing.TokenVendorPrefix, the same source
	// /v1/models and the resolver use, so a listed name equals a routable name).
	// A model the resolver will dispatch for this token is reachable, so the
	// unknown-model redirect must see it as callable and existing — otherwise it
	// treats a routable vendor model (e.g. a bare name served under an empty
	// prefix override) as unknown and reroutes it to the fallback. The server
	// composition above cannot carry these: vendor-account models are not mapping
	// views. vendorModelFlavorSets returns nil unless the vendor-accounts flag is
	// on, the principal is a user and a routing store is wired, so this is a
	// no-op for every token with no vendor access. A vendor read error leaves the
	// set nil or partial and is not acted on here (the completeness flag is for the
	// generated-alias derivation, which fails closed on it); that is this fold's
	// unchanged, best-effort behavior.
	vendor, _ := s.vendorModelFlavorSets(ctx, token)
	for name, flavors := range vendor {
		if _, ok := flavors[flavor]; !ok {
			continue
		}
		callable[name] = struct{}{}
		existing[name] = struct{}{}
	}
	capable, err := s.capableNames(ctx, callable, visible, idx, overlay, capabilityRequest{flavor: requestFlavor, required: required, emulationAllowed: token.DecisionsEmulation})
	if err != nil {
		return emptyModelOffering()
	}
	addVendorDecisionCandidates(capable, callable, vendor, flavor, required)
	return ModelOffering{
		Callable: callable,
		Capable:  capable,
		Existing: existing,
	}
}

// addVendorDecisionCandidates adds to capable the callable vendor decision
// models (the names the vendor overlay lists under the decisions flavor,
// vendorModelServedFlavors) for a decision request: flavor (coarse, as
// ModelOfferingFor folds it) is decisions, which /v1/decisions and
// /v1/systemone share, and required is exactly [any_decision]. That is the one
// request the resolver opts into the vendor path (ADR-100), and such a model is
// served by either decision endpoint, so it is a redirect candidate for both.
// capableNames cannot see it, because it folds mapping views and a vendor model
// has none. Every other flavor or list adds nothing, as the resolver serves
// none of them from a vendor account. Like the listing's flags
// (overlayVendorDecisionFlags) it is ORed in, also for a name a self-hosted
// model shares.
func addVendorDecisionCandidates(capable, callable map[string]struct{}, vendor map[string]map[string]struct{}, flavor string, required []string) {
	if flavor != routing.APIFlavorDecisions || len(required) != 1 || required[0] != routing.CapabilityAnyDecision {
		return
	}
	for name, flavors := range vendor {
		if _, ok := flavors[routing.APIFlavorDecisions]; !ok {
			continue
		}
		if _, ok := callable[name]; ok {
			capable[name] = struct{}{}
		}
	}
}

// capabilityRequest is the request shape capableNames folds capabilities for:
// the flavor, the required capabilities, and whether decision emulation is
// allowed for the caller.
type capabilityRequest struct {
	flavor           string
	required         []string
	emulationAllowed bool
}

// capableNames narrows callable to the names that carry every capability in
// required (ModelOffering.Capable). It folds over the same token-filtered views
// the listing folds over for this token (Models() reads visibleMappingViews),
// with the listing's own rules: for a model name, the listing's own fold for
// that capability (imageFlagsByName for "image", imageEditFlagsByName for
// "image_edit", speechFlagsByName for "speech", transcriptionFlagsByName for
// "transcription"), and groupCapabilityFlags over the group overlay for a group
// name -- so Capable and the listing's ModelDTO flags are one rule, not two.
// idx is the caller's runtime-spec index and must cover views; capableNames
// makes no spec read of its own. requestFlavor is the flavor the request was
// asked under (not normalised: openai_decisions stays fine), which only the
// any_decision fold reads, to judge the route of the decision endpoint asked.
//
// "image", "image_edit", "speech" and "transcription" are the capabilities with
// a fold here; any other makes the result empty (fail-closed), alone or beside
// one that has a fold. "image_edit" is DERIVED (routing.ImpliedImageEdit), which
// is why it is handled here at all: with no fold for it, an edit request for an
// unknown model found Capable empty and the preflight redirect, which needs a
// capable candidate, was dead for edits -- a bare 404 instead of the redirect.
// "speech" (/v1/audio/speech) is folded by speechFlagsByName and "transcription"
// (/v1/audio/transcriptions) by its twin transcriptionFlagsByName, the places the
// openai_audio flavor meets the (speech, yes) and (transcription, yes) verdicts:
// each offers the flavor ONLY behind its own verdict, so a model that was never
// probed, or probed "no", stays callable for the flavor and is never a redirect
// candidate, and a speech verdict never makes a transcription candidate (nor the
// reverse). A request requiring more than one folded capability gets the
// intersection. An error is a failed capability read, which the caller turns
// into the all-or-nothing empty offering.
func (s *Service) capableNames(ctx context.Context, callable map[string]struct{}, views []mappingView, idx runtimeSpecIndex, overlay groupOverlayInputs, req capabilityRequest) (map[string]struct{}, error) {
	requestFlavor, required, emulationAllowed := req.flavor, req.required, req.emulationAllowed
	if len(required) == 0 {
		return callable, nil
	}
	for _, capability := range required {
		if !hasCapabilityFold(capability) {
			return map[string]struct{}{}, nil
		}
	}
	mappingIDs := make([]string, len(views))
	for i, view := range views {
		mappingIDs[i] = view.mapping.ID
	}
	capsByMapping, err := s.routes.MappingCapabilitiesForMappings(ctx, mappingIDs)
	if err != nil {
		return nil, err
	}
	// The group fold reads only the overlay's members, which no flavor rule
	// changes; the served rule is the one the listing's Image fold uses.
	entries, _ := buildGroupOverlay(overlay, perNameFlavors(views, idx, servedFlavorRule(emulationAllowed)))
	folds := make([]map[string]bool, len(required))
	for i, capability := range required {
		flags := capabilityFlagsByName(capability, requestFlavor, views, capsByMapping, idx, emulationAllowed)
		for name, flag := range groupCapabilityFlags(entries, flags) {
			flags[name] = flag
		}
		folds[i] = flags
	}
	return namesInEveryFold(callable, folds), nil
}

// namesInEveryFold returns the names in callable that every fold flags true:
// the intersection capableNames needs when a request requires several
// capabilities.
func namesInEveryFold(callable map[string]struct{}, folds []map[string]bool) map[string]struct{} {
	out := make(map[string]struct{})
	for name := range callable {
		capable := true
		for _, flags := range folds {
			if !flags[name] {
				capable = false
				break
			}
		}
		if capable {
			out[name] = struct{}{}
		}
	}
	return out
}

// hasCapabilityFold reports whether capability is one capableNames can fold:
// the closed set of capabilities that have a fold: image, image_edit, speech,
// transcription and decision. Keep it in step with capabilityFlagsByName.
func hasCapabilityFold(capability string) bool {
	switch capability {
	case routing.CapabilityImage, routing.CapabilityImageEdit, routing.CapabilitySpeech, routing.CapabilityTranscription, routing.CapabilityDecision,
		routing.CapabilityDecisionOpenAI, routing.CapabilityAnyDecision:
		return true
	}
	return false
}

// capabilityFlagsByName is the per-model-name fold for one capability that
// hasCapabilityFold admitted: the listing's own fold for it, so Capable and
// the portal's flags are one rule. capsByMapping is the batch capability read,
// keyed by mapping id, and idx covers views. The map is fresh each call, so the
// caller may add its group names to it.
//
// Every capability hasCapabilityFold admits has its own case here. The default is
// FAIL-CLOSED -- an empty map, so nothing is offered -- rather than the image fold:
// a capability added to hasCapabilityFold but not to this switch must offer
// nothing, not silently inherit another capability's answer.
//
// emulationAllowed is the token's decisions_emulation opt-in, which the two
// decision folds need for an emulate route.
func capabilityFlagsByName(capability, requestFlavor string, views []mappingView, capsByMapping map[string][]routing.CapabilityRow, idx runtimeSpecIndex, emulationAllowed bool) map[string]bool {
	switch capability {
	case routing.CapabilityImage:
		return imageFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityImage), idx)
	case routing.CapabilityImageEdit:
		return imageEditFlagsByName(views, capsByMapping, idx)
	case routing.CapabilitySpeech:
		return speechFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilitySpeech), idx)
	case routing.CapabilityTranscription:
		return transcriptionFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityTranscription), idx)
	case routing.CapabilityDecision:
		return decisionFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityDecision), capabilityRowsFor(capsByMapping, routing.CapabilityDecisionOpenAI), idx, emulationAllowed)
	case routing.CapabilityDecisionOpenAI:
		return decisionOpenAIFlagsByName(views, capabilityRowsFor(capsByMapping, routing.CapabilityDecisionOpenAI), idx)
	case routing.CapabilityAnyDecision:
		return anyDecisionFlagsByName(views, capsByMapping, idx, requestFlavor, emulationAllowed)
	default:
		return map[string]bool{}
	}
}

// emptyModelOffering is the ALL-OR-NOTHING store-error result: every set empty,
// never a half-built answer. See ModelOfferingFor for why the failure direction
// is the opposite of the listing's fail-open.
func emptyModelOffering() ModelOffering {
	return ModelOffering{Callable: map[string]struct{}{}, Capable: map[string]struct{}{}, Existing: map[string]struct{}{}}
}

// seedModelOffering is the unconfigured-routing-store fallback, the one place
// where the sets agree with the listing by construction: it mirrors
// ModelsForFlavor's seed models so the answers match what /v1/models actually
// served. The seeds expose the text flavors (seedAPIFlavors), so on those each
// is both callable and existing; any other flavor, openai_images and
// openai_audio included, offers nothing at all. The seeds carry no capability,
// so with a required capability none of them is Capable.
func seedModelOffering(flavor string, required []string) ModelOffering {
	out := emptyModelOffering()
	if !isSeedAPIFlavor(flavor) {
		return out
	}
	for _, name := range seedModelNames {
		out.Callable[name] = struct{}{}
		out.Existing[name] = struct{}{}
	}
	if len(required) == 0 {
		out.Capable = out.Callable
	}
	return out
}

// callableNamesForFlavor narrows the listing composition's pre-suppression map
// — "token-filtered, but before the model_settings hidden/locked names were
// dropped, and with every active group regardless of its display visibility" —
// to the ACCESS set for one flavor. See ModelOffering.Callable.
func callableNamesForFlavor(preSuppress map[string]map[string]struct{}, flavor string, visByLower map[string]string) map[string]struct{} {
	out := make(map[string]struct{})
	for name, flavors := range preSuppress {
		if _, ok := flavors[flavor]; !ok {
			continue
		}
		// The one suppression value that must NOT survive into the access set.
		// "locked" is group-only: a direct request for it is refused outright
		// (DirectAllowed → ErrNoModelRoute), for a group name exactly as for a
		// model name. Keeping it here would both stop widened mode redirecting
		// the very "exists but you cannot call it" case it is for, AND make a
		// locked name an eligible redirect TARGET — rerouting the request onto a
		// name that then fails to route, under a model the client never sent.
		// "hidden" stays: it is display-only and routes fine.
		if isLocked(visByLower[strings.ToLower(strings.TrimSpace(name))]) {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

// decisionEndpointNames is every name among views that the ONE decision
// endpoint named by requestFlavor serves (routing.MappingServesDecisionEndpoint
// for at least one of its mappings: openai_decisions by decisions_mode, the
// coarse decisions, POST /v1/systemone, by systemone_mode), plus every group
// with such an offerable member. Like the listing's flavor fold it reads an
// application whose spec read failed by its own modes (fail-open), and idx must
// cover views. emulationAllowed is the token's decisions_emulation opt-in,
// without which an emulate route serves nothing.
func decisionEndpointNames(views []mappingView, idx runtimeSpecIndex, overlay groupOverlayInputs, requestFlavor string, emulationAllowed bool) map[string]struct{} {
	rule := func(app routing.Application, eff routing.EffectiveSpecFields, flavor string) bool {
		return flavor == routing.APIFlavorDecisions && routing.MappingServesDecisionEndpoint(app, eff, requestFlavor, emulationAllowed)
	}
	perName := perNameFlavors(views, idx, rule)
	out := make(map[string]struct{})
	for name, flavors := range perName {
		if _, ok := flavors[routing.APIFlavorDecisions]; ok {
			out[name] = struct{}{}
		}
	}
	entries, _ := buildGroupOverlay(overlay, perName)
	for _, e := range entries {
		if _, ok := e.Flavors[routing.APIFlavorDecisions]; ok {
			out[e.Name] = struct{}{}
		}
	}
	return out
}

// keepNames deletes from names every name that is not in keep.
func keepNames(names, keep map[string]struct{}) {
	for name := range names {
		if _, ok := keep[name]; !ok {
			delete(names, name)
		}
	}
}

// existingNamesForFlavor is every name that exists at all for one flavor: the
// models plus the group names. A model exists under the flavor when one of its
// mappings passes the flavor half (routing.MappingHasAPIFlavor), and a group
// when one of its offerable members does: the overlay below folds the same
// flavor-half map, never the served one.
//
// It is built WITHOUT the token filter and without the visibility overlay: a
// model the token cannot see still exists, and conflating the two would make
// every invisible model look unknown. Hence the caller's UNFILTERED views, an
// idx that covers them, and the group overlay's suppress set discarded.
func existingNamesForFlavor(views []mappingView, idx runtimeSpecIndex, overlay groupOverlayInputs, flavor string) map[string]struct{} {
	out := make(map[string]struct{})
	all := perNameFlavors(views, idx, routing.MappingHasAPIFlavor)
	for name, flavors := range all {
		if _, ok := flavors[flavor]; ok {
			out[name] = struct{}{}
		}
	}
	// Groups share the model namespace, so a group name exists too. The overlay
	// is built against the full per-name flavor map — a group is only offered
	// once it has an offerable member, so building it against anything less (an
	// empty map, say) would silently yield no groups at all. Visibility is
	// ignored on purpose: a hidden group is still a name that exists.
	entries, _ := buildGroupOverlay(overlay, all)
	for _, e := range entries {
		if _, ok := e.Flavors[flavor]; ok {
			out[e.Name] = struct{}{}
		}
	}
	return out
}
