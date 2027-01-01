package model

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRequestDetailTestDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	previousLogDB := LOG_DB
	LOG_DB = db
	require.NoError(t, LOG_DB.AutoMigrate(&RequestDetail{}, &Log{}))
	t.Cleanup(func() { LOG_DB = previousLogDB })
}

// TestGetAllRequestDetailsPaginationAndTokenUsage covers the two-step list:
// ordering, pagination, filters, and token-usage backfill matching the old
// JOIN+MAX semantics (multiple consume logs per request take the maximum).
func TestGetAllRequestDetailsPaginationAndTokenUsage(t *testing.T) {
	setupRequestDetailTestDB(t)

	details := []*RequestDetail{
		{CreatedAt: 100, RequestId: "req-oldest", UserId: 1, ModelName: "gemini-3-pro-preview", TokenName: "mai", ChannelId: 1},
		{CreatedAt: 400, RequestId: "", UserId: 1, ModelName: "gpt-6-astra", TokenName: "mai", ChannelId: 1},
		{CreatedAt: 200, RequestId: "req-middle", UserId: 2, ModelName: "gpt-6-astra", TokenName: "test", ChannelId: 2},
		{CreatedAt: 300, RequestId: "req-newest", UserId: 1, ModelName: "gemini-3-pro-preview", TokenName: "mai", ChannelId: 1},
	}
	for _, detail := range details {
		require.NoError(t, LOG_DB.Create(detail).Error)
	}
	logs := []*Log{
		{UserId: 1, Type: LogTypeConsume, RequestId: "req-newest", PromptTokens: 278, CompletionTokens: 0},
		{UserId: 1, Type: LogTypeConsume, RequestId: "req-middle", PromptTokens: 100, CompletionTokens: 10},
		// A second consume log for the same request: MAX semantics must win.
		{UserId: 1, Type: LogTypeConsume, RequestId: "req-middle", PromptTokens: 90, CompletionTokens: 12},
		// A non-consume log must be ignored.
		{UserId: 1, Type: LogTypeConsume + 1, RequestId: "req-oldest", PromptTokens: 999, CompletionTokens: 999},
	}
	for _, entry := range logs {
		require.NoError(t, LOG_DB.Create(entry).Error)
	}

	filter := RequestDetailFilter{ModelName: "gemini-3-pro-preview"}
	page, total, err := GetAllRequestDetails(filter, 0, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	require.Len(t, page, 2)
	// Newest id first; req-oldest has no consume log, so usage stays zero.
	assert.Equal(t, "req-newest", page[0].RequestId)
	assert.Equal(t, 278, page[0].PromptTokens)
	assert.Equal(t, 0, page[0].CompletionTokens)
	assert.Equal(t, "req-oldest", page[1].RequestId)
	assert.Equal(t, 0, page[1].PromptTokens)

	// Second page is empty; total still reflects the filter.
	page, total, err = GetAllRequestDetails(filter, 2, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Empty(t, page)

	// MAX over duplicated consume logs and filter by token name.
	filter = RequestDetailFilter{TokenName: "test"}
	page, total, err = GetAllRequestDetails(filter, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	assert.Equal(t, "req-middle", page[0].RequestId)
	assert.Equal(t, 100, page[0].PromptTokens, "multiple consume logs must aggregate with MAX")
	assert.Equal(t, 12, page[0].CompletionTokens)

	// Unfiltered listing and time-range filter.
	page, total, err = GetAllRequestDetails(RequestDetailFilter{}, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 4, total)
	require.Len(t, page, 4)
	assert.Equal(t, "req-newest", page[0].RequestId, "unfiltered page orders by id desc")

	page, total, err = GetAllRequestDetails(RequestDetailFilter{StartTimestamp: 200, EndTimestamp: 300}, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Equal(t, "req-newest", page[0].RequestId)

	// Single-body fetch keeps the same usage semantics.
	body, err := GetRequestDetailBody(int(page[0].Id))
	require.NoError(t, err)
	assert.Equal(t, "req-newest", body.RequestId)
}

// TestRequestDetailMigrationAddsFilterIndexes asserts the model carries the
// filter indexes (model_name/token_name) the optimized list queries rely on.
func TestRequestDetailMigrationAddsFilterIndexes(t *testing.T) {
	setupRequestDetailTestDB(t)
	for _, index := range []string{
		"idx_request_details_model_name",
		"idx_request_details_token_name",
		"idx_request_details_created_at",
	} {
		assert.True(t, LOG_DB.Migrator().HasIndex(&RequestDetail{}, index), "missing index %s", index)
	}
}
