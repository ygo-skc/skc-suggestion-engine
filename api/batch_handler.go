package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	cModel "github.com/ygo-skc/skc-go/common/v3/model"
	cUtil "github.com/ygo-skc/skc-go/common/v3/util"
	"github.com/ygo-skc/skc-go/common/v3/ygo"
	"github.com/ygo-skc/skc-suggestion-engine/downstream"
	"github.com/ygo-skc/skc-suggestion-engine/model"
	"github.com/ygo-skc/skc-suggestion-engine/suggest"
	"github.com/ygo-skc/skc-suggestion-engine/validation"
)

const (
	batchCardInfoOp        = "Batch Card Info"
	batchCardSuggestionsOp = "Batch Card Suggestions"
	batchCardSupportOp     = "Batch Card Support"
)

func getBatchCardInfo(res http.ResponseWriter, req *http.Request) {
	logger, ctx := cUtil.InitRequest(req.Context(), apiName, batchCardInfoOp)
	logger.Info("Getting batch card info")

	if reqBody := parseBatchRequestBody(ctx, res, req); reqBody == nil {
		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(
			cModel.BatchCardData[cModel.CardIDs]{
				CardInfo:         make(cModel.CardDataMap, 0),
				UnknownResources: make(cModel.CardIDs, 0),
			},
		); err != nil {
			logger.Error("Could not encode empty batch card info response", slog.Any("err", err))
		}
		return
	} else if cardsProto, err := downstream.YGO.CardService.GetCardsByIDProto(ctx, reqBody.CardIDs); err != nil {
		err.HandleServerResponse(res)
		return
	} else {
		if len(cardsProto.UnknownResources) > 0 {
			logger.Warn("Some card IDs in batch request are not valid (no card data found in DB)",
				slog.Any("unknown_resources", cardsProto.UnknownResources))
		}

		batchCardData := cModel.BatchCardDataFromProto[cModel.CardIDs](cardsProto, cModel.CardIDAsKey)
		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(batchCardData); err != nil {
			logger.Error("Could not encode batch card info response", slog.Any("err", err))
		}
		return
	}
}

func parseBatchRequestBody(ctx context.Context, res http.ResponseWriter, req *http.Request) *cModel.BatchCardIDs {
	logger := cUtil.RetrieveLogger(ctx)
	var reqBody cModel.BatchCardIDs
	if err := json.NewDecoder(req.Body).Decode(&reqBody); err != nil {
		logger.Error("Error occurred while reading batch request body", slog.Any("err", err))
		cModel.HandleServerResponse(cModel.APIError{Message: "Body could not be deserialized", StatusCode: http.StatusBadRequest}, res)
		return nil
	}

	// validate body
	if err := validation.ValidateBatchCardIDs(reqBody); err != nil {
		err.HandleServerResponse(res)
		return nil
	}

	if len(reqBody.CardIDs) == 0 {
		logger.Warn("Batch card req body has no card ID's")
		return nil
	}

	logger.Info("Batch request parsed", slog.Int("card_id_count", len(reqBody.CardIDs)))
	return &reqBody
}

func getBatchSuggestionsHandler(res http.ResponseWriter, req *http.Request) {
	logger, ctx := cUtil.InitRequest(req.Context(), apiName, batchCardSuggestionsOp)
	logger.Info("Batch card suggestions requested")

	if reqBody := parseBatchRequestBody(ctx, res, req); reqBody == nil {
		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(
			model.BatchCardSuggestions[cModel.CardIDs]{
				NamedMaterials:        make([]model.CardReference, 0),
				NamedReferences:       make([]model.CardReference, 0),
				MaterialArchetypes:    make([]string, 0),
				ReferencedArchetypes:  make([]string, 0),
				UnknownResources:      make(cModel.CardIDs, 0),
				IntersectingResources: make(cModel.CardIDs, 0),
			},
		); err != nil {
			logger.Error("Could not encode empty batch card suggestions response", slog.Any("err", err))
		}
		return
	} else if cardsProto, err := downstream.YGO.CardService.GetCardsByIDProto(ctx, reqBody.CardIDs); err != nil {
		err.HandleServerResponse(res)
		return
	} else {
		ccIDs, relevantArchetypes, err := suggest.FetchMetadata(ctx, reqBody.CardIDs, skcSuggestionEngineDBInterface)
		if err != nil {
			logger.Error("Failed to retrieve suggestion metadata", slog.Any("err", err))
			err.HandleServerResponse(res)
			return
		}

		subjects := cModel.BatchCardDataFromProto[cModel.CardIDs](cardsProto, cModel.CardIDAsKey)
		suggestions := getBatchSuggestions(ctx, *subjects, relevantArchetypes, ccIDs)

		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(suggestions); err != nil {
			logger.Error("Could not encode batch card suggestions response", slog.Any("err", err), slog.Int("card_id_count", len(reqBody.CardIDs)))
		}
		return
	}
}

func getBatchSuggestions(ctx context.Context, subjects cModel.BatchCardData[cModel.CardIDs], relevantArchetypes []string,
	ccIDs map[string]uint32) model.BatchCardSuggestions[cModel.CardIDs] {
	suggestionByCardName := generateBatchSuggestionData(ctx, subjects, relevantArchetypes)

	uniqueNamedMaterialsByCardID, uniqueNamedReferencesByCardIDs := make(map[string]*model.CardReference, 5), make(map[string]*model.CardReference, 5)
	uniqueMaterialArchetypes, uniqueReferencedArchetypes := make(map[string]struct{}, 5), make(map[string]struct{}, 5)

	suggestions := model.BatchCardSuggestions[cModel.CardIDs]{
		UnknownResources:      subjects.UnknownResources,
		IntersectingResources: make(cModel.CardIDs, 0, 5),
		NamedMaterials:        make([]model.CardReference, 0, 5),
		NamedReferences:       make([]model.CardReference, 0, 5),
		MaterialArchetypes:    make([]string, 0, 5),
		ReferencedArchetypes:  make([]string, 0, 5)}

	for cardName, s := range suggestionByCardName {
		model.RemoveSelfReference(cardName, &s.NamedReferences)
		parseSuggestionReferences(s.NamedMaterials, uniqueNamedMaterialsByCardID, subjects.CardInfo, &suggestions.IntersectingResources)
		parseSuggestionReferences(s.NamedReferences, uniqueNamedReferencesByCardIDs, subjects.CardInfo, &suggestions.IntersectingResources)
		groupArchetypes(s.MaterialArchetypes, uniqueMaterialArchetypes, &suggestions.MaterialArchetypes)
		groupArchetypes(s.ReferencedArchetypes, uniqueReferencedArchetypes, &suggestions.ReferencedArchetypes)
	}

	suggestions.RelevantArchetypes = relevantArchetypes // this is all archetypes the card belongs to

	suggestions.NamedMaterials = getUniqueReferences(uniqueNamedMaterialsByCardID)
	suggestions.NamedReferences = getUniqueReferences(uniqueNamedReferencesByCardIDs)

	slices.SortStableFunc(suggestions.NamedMaterials, suggest.SortCardReferences(ccIDs))
	slices.SortStableFunc(suggestions.NamedReferences, suggest.SortCardReferences(ccIDs))
	slices.Sort(suggestions.RelevantArchetypes)
	slices.Sort(suggestions.MaterialArchetypes)
	slices.Sort(suggestions.ReferencedArchetypes)
	slices.Sort(suggestions.IntersectingResources)
	slices.Sort(suggestions.UnknownResources)

	return suggestions
}

func generateBatchSuggestionData(ctx context.Context,
	subjects cModel.BatchCardData[cModel.CardIDs], relevantArchetypes []string) map[string]model.CardSuggestions {
	numSubjects := len(subjects.CardInfo)
	materialTextByCardName, effectTextByCardName := make(map[string]string, numSubjects), make(map[string]string, numSubjects)
	var fullText4AllCards strings.Builder
	for _, card := range subjects.CardInfo {
		materialText := cModel.GetPotentialMaterialsAsString(card)
		materialTextByCardName[card.GetName()] = materialText
		effectTextByCardName[card.GetName()] = strings.ReplaceAll(card.GetEffect(), materialText, "")
		fullText4AllCards.WriteString(card.GetEffect())
		fullText4AllCards.WriteByte('\n')
	}

	usd := suggest.GenerateUnparsedSuggestionData(ctx,
		suggest.QuotedStringRegex.FindAllString(fullText4AllCards.String(), -1), relevantArchetypes)

	suggestionByCardName := make(map[string]model.CardSuggestions, numSubjects)
	for cardName := range materialTextByCardName {
		suggestionByCardName[cardName] = suggest.ParseSuggestionData(cardName, materialTextByCardName[cardName], effectTextByCardName[cardName], usd)
	}

	return suggestionByCardName
}

func groupArchetypes(archetypesToParse []string, uniqueArchetypeSet map[string]struct{}, uniqueArchetypes *[]string) {
	for _, archetype := range archetypesToParse {
		if _, exists := uniqueArchetypeSet[archetype]; !exists {
			uniqueArchetypeSet[archetype] = struct{}{}
			*uniqueArchetypes = append(*uniqueArchetypes, archetype)
		}
	}
}

// uses references for a card and builds upon uniqueReferencesByCardID and uniqueReferences
func parseSuggestionReferences(
	referencesToParse []model.CardReference,
	uniqueReferencesByCardID map[string]*model.CardReference,
	subjects cModel.CardDataMap,
	intersectingResources *cModel.CardIDs,
) {
	for _, suggestion := range referencesToParse {
		suggestionID := suggestion.Card.GetID()
		_, refPreviouslyAdded := uniqueReferencesByCardID[suggestionID]
		_, isIntersecting := subjects[suggestionID]

		switch {
		case refPreviouslyAdded:
			uniqueReferencesByCardID[suggestionID].Occurrences += suggestion.Occurrences
		case isIntersecting:
			if !slices.Contains(*intersectingResources, suggestionID) {
				*intersectingResources = append(*intersectingResources, suggestionID)
			}
		default:
			uniqueReferencesByCardID[suggestionID] = &model.CardReference{Card: suggestion.Card, Occurrences: suggestion.Occurrences}
		}
	}
}

func getUniqueReferences(uniqueReferences map[string]*model.CardReference) []model.CardReference {
	references := make([]model.CardReference, 0, len(uniqueReferences))
	for _, ref := range uniqueReferences {
		references = append(references, *ref)
	}

	return references
}

func getBatchSupportHandler(res http.ResponseWriter, req *http.Request) {
	logger, ctx := cUtil.InitRequest(req.Context(), apiName, batchCardSupportOp)
	logger.Info("Batch card support requested")

	if reqBody := parseBatchRequestBody(ctx, res, req); reqBody == nil {
		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(
			model.BatchCardSupport[cModel.CardIDs]{
				ReferencedBy:          make([]model.CardReference, 0),
				MaterialFor:           make([]model.CardReference, 0),
				UnknownResources:      make(cModel.CardIDs, 0),
				IntersectingResources: make(cModel.CardIDs, 0),
			},
		); err != nil {
			logger.Error("Could not encode empty batch card support response", slog.Any("err", err))
		}
		return
	} else if cardsProto, err := downstream.YGO.CardService.GetCardsByIDProto(ctx, reqBody.CardIDs); err != nil {
		err.HandleServerResponse(res)
		return
	} else {
		subjects := cModel.BatchCardDataFromProto[cModel.CardIDs](cardsProto, cModel.CardIDAsKey)
		res.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(res).Encode(getBatchSupport(ctx, *subjects, nil)); err != nil {
			logger.Error("Could not encode batch card support response", slog.Any("err", err))
		}
		return
	}
}

func getBatchSupport(ctx context.Context, requestedCards cModel.BatchCardData[cModel.CardIDs], ccIDs map[string]uint32) model.BatchCardSupport[cModel.CardIDs] {
	var ccIDsAWG *cUtil.AtomicWaitGroup[ygo.GetCardColorsResponse]
	if ccIDs == nil {
		var wg sync.WaitGroup
		ccIDsAWG = cUtil.NewAtomicWaitGroup[ygo.GetCardColorsResponse](&wg)
		go func(awg *cUtil.AtomicWaitGroup[ygo.GetCardColorsResponse]) {
			cc, _ := downstream.YGO.CardService.GetCardColorsProto(ctx) // retrieve card color IDs
			awg.Store(cc)                                               // TODO: handle error
		}(ccIDsAWG)
	}

	support := model.BatchCardSupport[cModel.CardIDs]{
		IntersectingResources: make(cModel.CardIDs, 0, 5),
		UnknownResources:      requestedCards.UnknownResources,
	}

	cardNames := make([]string, len(requestedCards.CardInfo))
	ind := 0
	for _, card := range requestedCards.CardInfo {
		cardNames[ind] = card.GetName()
		ind++
	}

	if cardRefsProto, err := downstream.YGO.CardService.GetCardsReferencingNameInEffectProto(ctx, cardNames); err != nil {
		// TODO: error handling
	} else {
		uniqueReferenceByCardID, uniqueMaterialByCardIDs := make(map[string]*model.CardReference), make(map[string]*model.CardReference)
		for _, card := range requestedCards.CardInfo {
			referencedBy, materialFor := determineSupportCards(card, cModel.YGOCardListRESTFromProto(cardRefsProto))
			if len(referencedBy) > 0 {
				parseSuggestionReferences(referencedBy, uniqueReferenceByCardID, requestedCards.CardInfo, &support.IntersectingResources)
			}
			if len(materialFor) > 0 {
				parseSuggestionReferences(materialFor, uniqueMaterialByCardIDs, requestedCards.CardInfo, &support.IntersectingResources)
			}
		}

		support.ReferencedBy = getUniqueReferences(uniqueReferenceByCardID)
		support.MaterialFor = getUniqueReferences(uniqueMaterialByCardIDs)

		slices.Sort(support.IntersectingResources)
		slices.Sort(support.UnknownResources)
		if ccIDsAWG != nil {
			ccIDs = ccIDsAWG.Load().GetValues()
		}
		slices.SortStableFunc(support.ReferencedBy, suggest.SortCardReferences(ccIDs))
		slices.SortStableFunc(support.MaterialFor, suggest.SortCardReferences(ccIDs))
	}
	return support
}
