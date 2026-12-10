package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	cModel "github.com/ygo-skc/skc-go/common/v3/model"
	cUtil "github.com/ygo-skc/skc-go/common/v3/util"
	"github.com/ygo-skc/skc-suggestion-engine/model"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	intervalFormat = "2006-01-02"

	maxBlackListPhraseLength = 40

	// MongoDB's $rankFusion merges each input pipeline via Reciprocal Rank Fusion:
	// score = Σ weightᵢ · 1/(rrfRankConstant + rankᵢ). The rank constant is fixed by
	// MongoDB (not configurable) but is needed here to reason about the score's scale.
	//
	// It also governs a dominance-vs-consensus tradeoff. Because it sits inside the
	// reciprocal, it reshapes the gap between adjacent ranks (it is NOT a flat offset):
	// a small constant makes the curve steep, so the #1 result of a single pipeline can
	// out-score a card that ranks well in BOTH pipelines (dominance) — a large constant
	// flattens the curve, so agreement across pipelines can overtake a lone top hit
	// (consensus). Since fusion is an additive sum, a steep curve lets one pipeline's top
	// result swamp the sum, while too flat a curve makes rank position meaningless. 60 is
	// the well-worn middle ground: consensus can win, but position still carries weight.
	rrfRankConstant = 60.0

	vectorPipelineWeight = 0.65
	textPipelineWeight   = 0.35

	// Largest fusion score a document can reach (ranked #1 in every input pipeline).
	maxFusionScore = (vectorPipelineWeight + textPipelineWeight) / (rrfRankConstant + 1)

	// Metadata boosts using fusion score so boosts aren't ingored or boosting too heavily
	sharedTypeBoost        = 0.03 * maxFusionScore
	sharedAttributeBoost   = 0.05 * maxFusionScore
	sharedMonsterTypeBoost = 0.08 * maxFusionScore

	vectorSearchCandidateLimit = 30
)

// interface
type SKCSuggestionEngineDAO interface {
	GetSKCSuggestionDBVersion(context.Context) (string, *cModel.APIError)

	InsertTrafficData(context.Context, model.TrafficAnalysis) *cModel.APIError
	GetTrafficData(context.Context, model.ResourceName, time.Time, time.Time) ([]model.TrafficResourceUtilizationMetric, *cModel.APIError)

	IsBlackListed(context.Context, string, string) (bool, *cModel.APIError)

	GetCardOfTheDay(context.Context, string, int) (*string, *cModel.APIError)
	GetHistoricalCardOfTheDayData(context.Context, int) ([]string, *cModel.APIError)
	InsertCardOfTheDay(context.Context, model.CardOfTheDay) *cModel.APIError

	GetArchetypeMembers(context.Context, string) ([]string, []string, []string, *cModel.APIError)
	GetRelevantArchetypes(context.Context, cModel.CardIDs) ([]string, *cModel.APIError)

	SearchSimilarCards(context.Context, cModel.YGOCard, []float32) ([]model.VectorSearchResult, *cModel.APIError)
	SemanticKeywordSearch(context.Context, string, []float32) ([]model.VectorSearchResult, *cModel.APIError)

	GetCardMechanics(context.Context, string) (*model.CardMechanic, *cModel.APIError)
}

// impl
type SKCSuggestionEngineDAOImplementation struct{}

// Retrieves the version number of the SKC Suggestion DB or throws an error if an exception occurs.
func (impl SKCSuggestionEngineDAOImplementation) GetSKCSuggestionDBVersion(ctx context.Context) (string, *cModel.APIError) {
	var commandResult bson.M
	command := bson.D{{Key: "serverStatus", Value: 1}}

	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	if err := skcSuggestionDB.RunCommand(ctx, command).Decode(&commandResult); err != nil {
		cUtil.RetrieveLogger(ctx).Error("Error getting SKC Suggestion DB version", slog.Any("err", err))
		return "", &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get SKC Suggestion DB version."}
	} else {
		return fmt.Sprintf("%v", commandResult["version"]), nil
	}
}

// Will update the database with a new traffic record.
func (impl SKCSuggestionEngineDAOImplementation) InsertTrafficData(ctx context.Context, ta model.TrafficAnalysis) *cModel.APIError {
	logger := cUtil.RetrieveLogger(ctx)
	logger.Info("Inserting traffic data", slog.Any("resource", ta.ResourceUtilized), slog.Any("system", ta.Source))

	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	if res, err := trafficAnalysisCollection.InsertOne(ctx, ta); err != nil {
		logger.Error("Error inserting traffic data into DB", slog.Any("err", err))
		return &cModel.APIError{Message: "Error occurred while attempting to insert new traffic data.", StatusCode: http.StatusInternalServerError}
	} else {
		logger.Info("Successfully inserted traffic data into DB", slog.Any("id", res.InsertedID))
		return nil
	}
}

func (impl SKCSuggestionEngineDAOImplementation) GetTrafficData(
	ctx context.Context, resourceName model.ResourceName, from time.Time, to time.Time) ([]model.TrafficResourceUtilizationMetric, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	pipeline := mongo.Pipeline{
		{
			{Key: "$match",
				Value: bson.D{
					{Key: "resourceUtilized.name", Value: resourceName},
					{Key: "timestamp",
						Value: bson.D{
							{Key: "$gte", Value: from},
							{Key: "$lte", Value: to},
						},
					},
				},
			},
		},
		{
			{Key: "$group",
				Value: bson.D{
					{Key: "_id", Value: "$resourceUtilized.value"},
					{Key: "occurrences", Value: bson.D{{Key: "$sum", Value: 1}}},
				},
			},
		},
		{
			{Key: "$sort", Value: bson.D{
				{Key: "occurrences", Value: -1},
				{Key: "_id", Value: -1},
			}}},
		{{Key: "$limit", Value: 10}},
	}

	if cursor, err := trafficAnalysisCollection.Aggregate(ctx, pipeline); err != nil {
		logger.Error("Error retrieving traffic data",
			slog.String("resource", string(resourceName)), slog.String("from", from.Format(intervalFormat)), slog.String("to", to.Format(intervalFormat)), slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get traffic data."}
	} else {
		td := []model.TrafficResourceUtilizationMetric{}
		if err := cursor.All(ctx, &td); err != nil {
			logger.Error("Error retrieving traffic data",
				slog.String("resource", string(resourceName)), slog.String("from", from.Format(intervalFormat)), slog.String("to", to.Format(intervalFormat)), slog.Any("err", err))
			return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get traffic data."}
		}

		return td, nil
	}
}

func (impl SKCSuggestionEngineDAOImplementation) IsBlackListed(ctx context.Context, blackListType string, blackListPhrase string) (bool, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	blackListPhrase = sanitizeQueryInput(blackListPhrase)
	if blackListPhrase == "" || len(blackListPhrase) > maxBlackListPhraseLength {
		logger.Error("Rejecting black list check for invalid phrase", slog.String("type", blackListType), slog.Int("phrase_length", len(blackListPhrase)))
		return false, &cModel.APIError{Message: "Internal server error", StatusCode: http.StatusInternalServerError}
	}

	query := bson.M{"type": blackListType, "phrase": blackListPhrase}

	if count, err := blackListCollection.CountDocuments(ctx, query); err != nil {
		logger.Error("Error querying black list", slog.String("type", blackListType), slog.String("phrase", blackListPhrase), slog.Any("err", err))
		message := fmt.Sprintf("Black list query failed using type %s and phrase %s.", blackListType, blackListPhrase)
		return false, &cModel.APIError{Message: message, StatusCode: http.StatusInternalServerError}
	} else if count > 0 {
		logger.Info("Phrase is blacklisted", slog.String("phrase", blackListPhrase))
		return true, nil
	} else {
		return false, nil
	}
}

// sanitizeQueryInput trims surrounding whitespace and strips control characters from user-supplied input before it is used to build a query.
func sanitizeQueryInput(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func (impl SKCSuggestionEngineDAOImplementation) GetCardOfTheDay(ctx context.Context, date string, version int) (*string, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	query := bson.M{"date": date, "version": version}
	opts := options.FindOne().SetProjection( // select only these fields from collection
		bson.D{
			{Key: "cardID", Value: 1},
		},
	)

	var cotd model.CardOfTheDay
	if err := cardOfTheDayCollection.FindOne(ctx, query, opts).Decode(&cotd); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) { // no card of the day present in db for specified date
			return nil, nil
		}
		logger.Error("Error retrieving card of the day", slog.String("date", date), slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get card of the day."}
	}

	return &cotd.CardID, nil
}

func (impl SKCSuggestionEngineDAOImplementation) GetHistoricalCardOfTheDayData(ctx context.Context, version int) ([]string, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	query := bson.M{"version": version}
	opts := options.Find().SetProjection(
		bson.D{
			{Key: "_id", Value: 0},
			{Key: "cardID", Value: 1},
		},
	)

	cursor, err := cardOfTheDayCollection.Find(ctx, query, opts)
	if err != nil {
		logger.Error("Error retrieving card of the day history", slog.Int("version", version), slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving card of the day history"}
	}
	defer cursor.Close(ctx)

	historicalCOTD := make([]string, 0, 100)
	for cursor.Next(ctx) {
		var cotd model.CardOfTheDay
		if err := cursor.Decode(&cotd); err != nil {
			logger.Error("Error transforming DB data to COTD struct", slog.Int("version", version), slog.Any("err", err))
			continue
		}
		historicalCOTD = append(historicalCOTD, cotd.CardID)
	}

	// check if there was an error using cursor
	if err := cursor.Err(); err != nil {
		logger.Error("Error iterating card of the day history", slog.Int("version", version), slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving card of the day history"}
	}
	return historicalCOTD, nil
}

func (impl SKCSuggestionEngineDAOImplementation) InsertCardOfTheDay(ctx context.Context, cotd model.CardOfTheDay) *cModel.APIError {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	logger.Info("Inserting new COTD", slog.String("id", cotd.CardID), slog.Int("version", cotd.Version))

	if _, err := cardOfTheDayCollection.InsertOne(ctx, cotd); err != nil {
		logger.Error("Could not insert card of the day", slog.Any("err", err))
		return &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error saving card of the day."}
	}

	logger.Info("Successfully inserted new card of the day.")
	return nil
}

func (impl SKCSuggestionEngineDAOImplementation) GetArchetypeMembers(ctx context.Context, archetype string) ([]string, []string, []string, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	logger.Info("Fetching archetype members")

	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	query := bson.M{"archetype": archetype}

	type archetypeMembers struct {
		Archetype        string   `bson:"archetype"`
		InheritMembers   []string `bson:"inheritMembers"`
		QualifiedMembers []string `bson:"qualifiedMembers"`
		ExcludedMembers  []string `bson:"excludedMembers"`
	}

	var members archetypeMembers
	if err := archetypeCollection.FindOne(ctx, query).Decode(&members); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			logger.Warn("Could not find archetype in DB", slog.Any("err", err))
			return nil, nil, nil, &cModel.APIError{StatusCode: http.StatusNotFound, Message: "Archetype does not exist"}
		}
		logger.Error("Error retrieving archetype data", slog.Any("err", err))
		return nil, nil, nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get archetype data"}
	}

	return members.InheritMembers, members.QualifiedMembers, members.ExcludedMembers, nil
}

func (impl SKCSuggestionEngineDAOImplementation) GetRelevantArchetypes(ctx context.Context, subjects cModel.CardIDs) ([]string, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	query := bson.M{
		"$or": bson.A{
			bson.M{"inheritMembers": bson.M{"$in": subjects}},
			bson.M{"qualifiedMembers": bson.M{"$in": subjects}},
		},
	}

	opts := options.Find().SetProjection(
		bson.D{
			{Key: "_id", Value: 0},
			{Key: "archetype", Value: 1},
		},
	)

	cursor, err := archetypeCollection.Find(ctx, query, opts)
	if err != nil {
		logger.Error("Error retrieving relevant archetypes from DB", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving archetype data"}
	}
	defer cursor.Close(ctx)

	type relevantArchetypes struct {
		Archetype string `bson:"archetype"`
	}

	var ra []relevantArchetypes
	if err := cursor.All(ctx, &ra); err != nil {
		logger.Error("Error retrieving relevant archetypes from DB", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving archetype data"}
	}

	if err := cursor.Err(); err != nil {
		logger.Error("Error iterating relevant archetype DB data", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving archetype data"}
	}

	f := make([]string, len(ra))
	for i := range ra {
		f[i] = ra[i].Archetype
	}
	return f, nil
}

func (impl SKCSuggestionEngineDAOImplementation) SearchSimilarCards(ctx context.Context,
	subject cModel.YGOCard, queryVector []float32) ([]model.VectorSearchResult, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	logger.Info("Finding similar cards using card text")

	limit := vectorSearchCandidateLimit

	pipeline := mongo.Pipeline{
		rankFusionStage(subject.GetEffect(), queryVector, limit, subject.GetID()),
		{
			{Key: "$addFields", Value: bson.D{
				{Key: "fusionScore", Value: bson.D{{Key: "$meta", Value: "score"}}},
				{Key: "sharedType", Value: bson.D{
					{Key: "$cond", Value: bson.A{
						bson.D{{Key: "$eq", Value: bson.A{"$type", subject.GetColor()}}},
						1, 0,
					}},
				}},
				{Key: "sharedAttribute", Value: bson.D{
					{Key: "$cond", Value: bson.A{
						bson.D{{Key: "$eq", Value: bson.A{"$attribute", subject.GetAttribute()}}},
						1, 0,
					}},
				}},
				{Key: "sharedMonsterType", Value: bson.D{
					{Key: "$cond", Value: bson.A{
						bson.D{{Key: "$eq", Value: bson.A{"$monsterType", subject.GetMonsterType()}}},
						1, 0,
					}},
				}},
			}},
		},
		{
			{Key: "$addFields", Value: bson.D{
				{Key: "finalScore", Value: bson.D{
					{Key: "$add", Value: bson.A{
						"$fusionScore",
						bson.D{{Key: "$multiply", Value: bson.A{"$sharedType", sharedTypeBoost}}},
						bson.D{{Key: "$multiply", Value: bson.A{"$sharedAttribute", sharedAttributeBoost}}},
						bson.D{{Key: "$multiply", Value: bson.A{"$sharedMonsterType", sharedMonsterTypeBoost}}},
					}},
				}},
			}},
		},
		{
			{Key: "$sort", Value: bson.D{{Key: "finalScore", Value: -1}}},
		},
		{
			{Key: "$limit", Value: limit},
		},
		{
			{Key: "$project", Value: bson.D{
				{Key: "_id", Value: 0},
				{Key: "id", Value: 1},
				{Key: "text", Value: 1},
				{Key: "fusionScore", Value: 1},
				{Key: "sharedAttribute", Value: 1},
				{Key: "sharedMonsterType", Value: 1},
				{Key: "finalScore", Value: 1},
			}},
		},
	}

	cursor, err := cardEmbeddingCollection.Aggregate(ctx, pipeline)
	if err != nil {
		logger.Error("Error while searching for similar cards", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving similar cards"}
	}

	defer cursor.Close(ctx)

	results := make([]model.VectorSearchResult, 0, limit)
	for cursor.Next(ctx) {
		var r model.VectorSearchResult
		if err := cursor.Decode(&r); err != nil {
			logger.Error("Error transforming DB data to Vector Search struct", slog.Any("err", err))
			continue
		}
		results = append(results, r)
	}

	// check if there was an error using cursor
	if err := cursor.Err(); err != nil {
		logger.Error("Error parsing similar card search results", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error retrieving similar cards"}
	}

	return results, nil
}

func (impl SKCSuggestionEngineDAOImplementation) SemanticKeywordSearch(ctx context.Context,
	query string, queryVector []float32) ([]model.VectorSearchResult, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	logger.Info("Performing semantic keyword search")

	limit := vectorSearchCandidateLimit

	pipeline := mongo.Pipeline{
		rankFusionStage(query, queryVector, limit, ""),
		{
			{Key: "$addFields", Value: bson.D{
				{Key: "fusionScore", Value: bson.D{{Key: "$meta", Value: "score"}}},
			}},
		},
		{
			{Key: "$limit", Value: limit},
		},
		{
			{Key: "$project", Value: bson.D{
				{Key: "_id", Value: 0},
				{Key: "id", Value: 1},
				{Key: "text", Value: 1},
				{Key: "fusionScore", Value: 1},
			}},
		},
	}

	cursor, err := cardEmbeddingCollection.Aggregate(ctx, pipeline)
	if err != nil {
		logger.Error("Error while performing semantic keyword search", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error performing semantic keyword search"}
	}

	defer cursor.Close(ctx)

	results := make([]model.VectorSearchResult, 0, limit)
	for cursor.Next(ctx) {
		var r model.VectorSearchResult
		if err := cursor.Decode(&r); err != nil {
			logger.Error("Error transforming DB data to Vector Search struct", slog.Any("err", err))
			continue
		}
		results = append(results, r)
	}

	// check if there was an error using cursor
	if err := cursor.Err(); err != nil {
		logger.Error("Error parsing semantic keyword search results", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Error performing semantic keyword search"}
	}

	return results, nil
}

func (impl SKCSuggestionEngineDAOImplementation) GetCardMechanics(ctx context.Context, cardID string) (*model.CardMechanic, *cModel.APIError) {
	logger := cUtil.RetrieveLogger(ctx)
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	query := bson.M{"id": cardID}
	opts := options.FindOne().SetProjection( // _id is never used, don't pull it over the wire
		bson.D{
			{Key: "_id", Value: 0},
		},
	)

	var cardMechanics model.CardMechanic
	if err := cardMechanicCollection.FindOne(ctx, query, opts).Decode(&cardMechanics); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) { // no mechanics parsed for the requested card
			logger.Warn("Could not find card mechanics in DB")
			return nil, &cModel.APIError{StatusCode: http.StatusNotFound, Message: "Card mechanics data not found"}
		}
		logger.Error("Error retrieving card mechanics data", slog.Any("err", err))
		return nil, &cModel.APIError{StatusCode: http.StatusInternalServerError, Message: "Could not get card mechanics data"}
	}

	return &cardMechanics, nil
}
