package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"paperly/internal/domain"
)

func intPtr(i int) *int { return &i }

func newTestKid(name, code string) *domain.Kid {
	return &domain.Kid{
		Name:       name,
		Grade:      9,
		AccessCode: code,
		PinVersion: 1,
		Status:     domain.KidStatusActive,
	}
}

func TestGradeYearProfileChanges(t *testing.T) {
	ctx, db := t.Context(), openTestDB(t)
	r := NewKidRepoSQLite(db)
	year := domain.CurrentSchoolYear(time.Now())
	id, err := r.Insert(ctx, newTestKid("小明", "test1234"))
	require.NoError(t, err)
	check := func(want int) {
		t.Helper()
		k, err := r.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, k.GradeYear)
	}
	check(year)
	_, err = db.Write().ExecContext(ctx, `UPDATE kids SET grade_year=? WHERE id=?`, year-1, id)
	require.NoError(t, err)
	k := &domain.Kid{ID: id, Name: "改名", Grade: 9}
	require.NoError(t, r.Update(ctx, k))
	check(year - 1)
	require.NoError(t, r.SoftDelete(ctx, id))
	require.NoError(t, r.Restore(ctx, id))
	check(year)
	_, err = db.Write().ExecContext(ctx, `UPDATE kids SET grade_year=? WHERE id=?`, year-1, id)
	require.NoError(t, err)
	k.ExpectedGrade = intPtr(9)
	k.Grade = 8
	require.NoError(t, r.Update(ctx, k))
	check(year)
	k.ID = -1
	require.ErrorIs(t, r.Update(ctx, k), domain.ErrNotFound)
}

func TestAdvanceGradePreservesProfile(t *testing.T) {
	ctx := t.Context()
	r := NewKidRepoSQLite(openTestDB(t))
	id, err := r.Insert(ctx, newTestKid("新名字", "test1234"))
	require.NoError(t, err)
	year := domain.CurrentSchoolYear(time.Now())
	require.ErrorIs(t, r.AdvanceGrade(ctx, id, 9, year-1, 10, year), domain.ErrNotFound)
	require.NoError(t, r.AdvanceGrade(ctx, id, 9, year, 10, year+1))
	stale := &domain.Kid{ID: id, Name: "旧名字", Grade: 9, ExpectedGrade: intPtr(9)}
	require.ErrorIs(t, r.Update(ctx, stale), domain.ErrGradeChanged)
	require.ErrorIs(t, r.AdvanceGrade(ctx, id, 9, year+1, 13, year+5), domain.ErrNotFound)
	k, err := r.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "新名字", k.Name)
	require.Equal(t, 10, k.Grade)
	require.Equal(t, year+1, k.GradeYear)
	require.Equal(t, domain.KidStatusActive, k.Status)
	require.NoError(t, r.AdvanceGrade(ctx, id, 10, year+1, 13, year+4))
	require.ErrorIs(t, r.SoftDelete(ctx, id), domain.ErrNotFound)
	k, err = r.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, domain.KidStatusGraduated, k.Status)
	require.Equal(t, 12, k.Grade)
	require.Equal(t, year+4, k.GradeYear)
}

func TestCorrectFutureGraduations(t *testing.T) {
	ctx := t.Context()
	r := NewKidRepoSQLite(openTestDB(t))
	const year = 2030
	var ids [3]int64
	for i := range ids {
		id, err := r.Insert(ctx, newTestKid("future"+string(rune('a'+i)), "abcdefg"+string(rune('h'+i))))
		require.NoError(t, err)
		ids[i] = id
	}
	for i, gradeYear := range []int{year + 1, year, year - 1} {
		_, err := r.db.Write().ExecContext(ctx, `UPDATE kids SET grade=12, grade_year=?, status=? WHERE id=?`,
			gradeYear, domain.KidStatusGraduated, ids[i])
		require.NoError(t, err)
	}

	n, err := r.CorrectFutureGraduations(ctx, year)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	future, err := r.GetByID(ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, domain.KidStatusActive, future.Status)
	require.Equal(t, 12, future.Grade)
	require.Equal(t, year, future.GradeYear)
	for _, id := range ids[1:] {
		normal, err := r.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, domain.KidStatusGraduated, normal.Status)
	}
	n, err = r.CorrectFutureGraduations(ctx, year)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestKidRepoInsertGetRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "a7k2m9p4"))
	require.NoError(t, err)
	require.Positive(t, id)

	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "小明", got.Name)
	require.Equal(t, "a7k2m9p4", got.AccessCode)
	require.Equal(t, 9, got.Grade)
	require.Equal(t, 1, got.PinVersion)
	require.Empty(t, got.PinHash, "未显式写入 pin_hash 时落库为空串（NOT NULL，无 NULL 语义）")
	require.Equal(t, domain.KidStatusActive, got.Status)
}

func TestKidRepoGetByIDNotFound(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	_, err := repo.GetByID(ctx, 999)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func TestKidRepoListFilters(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	idA, _ := repo.Insert(ctx, newTestKid("A", "aaaaaaaa"))
	_, _ = repo.Insert(ctx, newTestKid("B", "bbbbbbbb"))
	_, _ = repo.Insert(ctx, &domain.Kid{
		Name: "C", Grade: 8, AccessCode: "cccccccc", Status: domain.KidStatusActive,
	})

	// Default lists active/graduated, excludes deleted.
	all, err := repo.List(ctx, domain.ListKidsFilter{})
	require.NoError(t, err)
	require.Len(t, all, 3)

	gradeTwo, err := repo.List(ctx, domain.ListKidsFilter{Grade: 8})
	require.NoError(t, err)
	require.Len(t, gradeTwo, 1)
	require.Equal(t, "C", gradeTwo[0].Name)

	// After soft-delete, default list does not contain it.
	require.NoError(t, repo.SoftDelete(ctx, idA))
	after, err := repo.List(ctx, domain.ListKidsFilter{})
	require.NoError(t, err)
	require.Len(t, after, 2)
	for _, s := range after {
		require.NotEqual(t, idA, s.ID)
	}

	deleted, err := repo.List(ctx, domain.ListKidsFilter{Status: domain.KidStatusDeleted})
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	require.Equal(t, idA, deleted[0].ID)

}

func TestKidRepoListIncludeDeleted(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	_, _ = repo.Insert(ctx, newTestKid("A", "aaaaaaaa"))
	graduated := newTestKid("B", "bbbbbbbb")
	graduated.Status = domain.KidStatusGraduated
	_, _ = repo.Insert(ctx, graduated)
	deletedID, _ := repo.Insert(ctx, newTestKid("C", "cccccccc"))
	require.NoError(t, repo.SoftDelete(ctx, deletedID))

	// Default excludes deleted.
	def, err := repo.List(ctx, domain.ListKidsFilter{})
	require.NoError(t, err)
	require.Len(t, def, 2)

	all, err := repo.List(ctx, domain.ListKidsFilter{IncludeDeleted: true})
	require.NoError(t, err)
	require.Len(t, all, 3)
}

func TestKidRepoRestore(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "a7k2m9p4"))
	require.NoError(t, err)
	require.NoError(t, repo.SoftDelete(ctx, id))

	require.NoError(t, repo.Restore(ctx, id))
	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, domain.KidStatusActive, got.Status)

	// Non-deleted status cannot be restored.
	require.ErrorIs(t, repo.Restore(ctx, id), domain.ErrNotFound)
}

func TestKidRepoUpdate(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	kid := newTestKid("旧名", "dddddddd")
	avatar := "kid.png"
	kid.Avatar = &avatar
	id, err := repo.Insert(ctx, kid)
	require.NoError(t, err)

	err = repo.Update(ctx, &domain.Kid{
		ID:     id,
		Name:   "新名",
		Grade:  8,
		Gender: intPtr(domain.KidGenderFemale),
		Track:  domain.KidTrackScience,
	})
	require.NoError(t, err)

	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "新名", got.Name)
	require.Equal(t, kid.Avatar, got.Avatar, "更新资料应保留头像")
	require.Equal(t, 8, got.Grade)
	require.Equal(t, domain.KidGenderFemale, *got.Gender)
	require.Equal(t, domain.KidTrackScience, got.Track, "track 应随 Update 写回")

	err = repo.Update(ctx, &domain.Kid{ID: 9999, Name: "x"})
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func TestKidRepoSoftDeleteNotFound(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	require.ErrorIs(t, repo.SoftDelete(ctx, 12345), domain.ErrNotFound)
}

func TestKidRepoExistsByAccessCode(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	exists, err := repo.ExistsByAccessCode(ctx, "zzzzzzzz")
	require.NoError(t, err)
	require.False(t, exists)

	_, err = repo.Insert(ctx, newTestKid("小明", "zzzzzzzz"))
	require.NoError(t, err)

	exists, err = repo.ExistsByAccessCode(ctx, "zzzzzzzz")
	require.NoError(t, err)
	require.True(t, exists)
}

func TestKidRepoExistsByName(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "a7k2m9p4"))
	require.NoError(t, err)

	exists, err := repo.ExistsByName(ctx, "小明", 0)
	require.NoError(t, err)
	require.True(t, exists)

	// Excluding self (update scenario): when only self occupies the name, it should be available.
	exists, err = repo.ExistsByName(ctx, "小明", id)
	require.NoError(t, err)
	require.False(t, exists)

	exists, err = repo.ExistsByName(ctx, "小红", 0)
	require.NoError(t, err)
	require.False(t, exists)

	// Globally unique: after soft-delete the name is still occupied.
	require.NoError(t, repo.SoftDelete(ctx, id))
	exists, err = repo.ExistsByName(ctx, "小明", 0)
	require.NoError(t, err)
	require.True(t, exists, "已软删的姓名也不可复用")
}

func TestKidRepoUniqueNameConstraint(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	_, err := repo.Insert(ctx, newTestKid("小明", "a7k2m9p4"))
	require.NoError(t, err)

	_, err = repo.Insert(ctx, newTestKid("小明", "b8l3n0q5"))
	require.Error(t, err, "唯一索引应拒绝重名插入")
}

func TestKidRepoGetByAccessCode(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "a7k2m9p4"))
	require.NoError(t, err)

	got, err := repo.GetByAccessCode(ctx, "a7k2m9p4")
	require.NoError(t, err)
	require.Equal(t, id, got.ID)

	_, err = repo.GetByAccessCode(ctx, "nope1234")
	require.ErrorIs(t, err, domain.ErrNotFound)

	// Soft-deleted → ErrNotFound (only exposes active).
	require.NoError(t, repo.SoftDelete(ctx, id))
	_, err = repo.GetByAccessCode(ctx, "a7k2m9p4")
	require.ErrorIs(t, err, domain.ErrNotFound)

	// Non-active (graduated) → ErrNotFound.
	grad := newTestKid("毕业", "grad0001")
	grad.Status = domain.KidStatusGraduated
	_, err = repo.Insert(ctx, grad)
	require.NoError(t, err)
	_, err = repo.GetByAccessCode(ctx, "grad0001")
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func TestKidRepoUpdateAccessCode(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "oldcode1"))
	require.NoError(t, err)

	require.NoError(t, repo.UpdateAccessCode(ctx, id, "newcode1"))

	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "newcode1", got.AccessCode)

	_, err = repo.GetByAccessCode(ctx, "oldcode1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	byNew, err := repo.GetByAccessCode(ctx, "newcode1")
	require.NoError(t, err)
	require.EqualValues(t, id, byNew.ID)
}

func TestKidRepoUpdateAccessCodeNotFoundWhenDeleted(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "delcode1"))
	require.NoError(t, err)
	require.NoError(t, repo.SoftDelete(ctx, id))

	require.ErrorIs(t, repo.UpdateAccessCode(ctx, id, "x"), domain.ErrNotFound)
}

func TestKidRepoUpdatePinHashSetAndClear(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "pincode1"))
	require.NoError(t, err)

	hash := "$2a$10$abcdefghijklmnopqrstuv"
	require.NoError(t, repo.UpdatePinHash(ctx, id, hash))
	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, hash, got.PinHash)

	// Clearing writes a placeholder (NOT NULL column, so never NULL).
	placeholder := "!"
	require.NoError(t, repo.UpdatePinHash(ctx, id, placeholder))
	got, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, placeholder, got.PinHash)
}

// pin_version increments on every PIN set and clear.
func TestKidRepoUpdatePinHashBumpsPinVersion(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewKidRepoSQLite(db)

	id, err := repo.Insert(ctx, newTestKid("小明", "pinver01"))
	require.NoError(t, err)

	got, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 1, got.PinVersion, "初始 pin_version = 1")

	hash := "$2a$10$abcdefghijklmnopqrstuv"
	require.NoError(t, repo.UpdatePinHash(ctx, id, hash))
	got, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 2, got.PinVersion, "设置 PIN 后 pin_version = 2")

	require.NoError(t, repo.UpdatePinHash(ctx, id, "!"))
	got, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, 3, got.PinVersion, "清除 PIN 后 pin_version = 3")
}
