package repository

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/module/orthanc/domain/entity"
)

// closedUnderClaim refuses the insert (another request holds the study) and
// has closed that upload by the time it is looked for.
type closedUnderClaim struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
	closed []entity.StudyUpload
}

func (closedUnderClaim) QueryRow(string, interface{}, interface{}) error {
	return &pgconn.PgError{Code: "23505"}
}

func (handler closedUnderClaim) Query(statement string, _ interface{}, target interface{}) error {
	if statement == selectTenantUploadsAnyStateSQL {
		*target.(*[]entity.StudyUpload) = handler.closed
	}
	return nil
}

// An upload that stored nothing, or whose study is the tenant's now, does not
// hold the study once closed: the claim is to be tried again, not refused.
func TestAClaimThatLostToAnUploadClosedSinceIsRetried(t *testing.T) {
	now := time.Now()
	for reason, holds := range map[entity.UploadClosedReason]bool{
		entity.UploadClosedAbandoned: false, entity.UploadClosedPromoted: false, entity.UploadClosedDeleted: true, entity.UploadClosedLegacy: true,
	} {
		held := entity.StudyUpload{ID: "u0", TenantID: "tenant-a", StudyInstanceUID: "1.2", UploadedByUserID: "other", Status: entity.UploadClosed, ClosedReason: reason, DeletedAt: &now}
		uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: closedUnderClaim{closed: []entity.StudyUpload{held}}}
		got, created, err := uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: "1.2", UploadedByUserID: "me"})
		require.False(t, created)
		if holds {
			require.NoError(t, err, reason)
			require.Equal(t, "u0", got.ID, reason)
		} else {
			require.ErrorIs(t, err, entity.ErrUploadTransitionLost, reason)
		}
	}
}
