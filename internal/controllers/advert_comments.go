package controllers

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"across/backend/internal/auth"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AdvertCommentController keeps TikTok-style comments on adverts: comments on the
// advert (newest first) and replies under each comment (oldest first). Every read is
// one page from an index and every count is a stored running total (migration 148),
// so the cost of a request does not grow with how busy an advert is.
type AdvertCommentController struct {
	db        *pgxpool.Pool
	jwtSecret string
	reactions *AdvertReactionController
}

func NewAdvertCommentController(db *pgxpool.Pool, jwtSecret string) *AdvertCommentController {
	return &AdvertCommentController{db: db, jwtSecret: jwtSecret, reactions: NewAdvertReactionController(db)}
}

const (
	commentPageSize      = 20
	commentMaxChars      = 500
	commentHideAtReports = 3
	// A comment folds away once at least this many people dislike it and dislikes are
	// more than twice the hearts.
	commentLowRatedMin = "5"
)

type advertComment struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	Name        string `json:"name"`
	AvatarURL   string `json:"avatar_url"`
	IsCreator   bool   `json:"is_creator"`
	Body        string `json:"body"`
	ReplyToName string `json:"reply_to_name,omitempty"`
	Replies     int64  `json:"replies"`
	CreatedAt   string `json:"created_at"`
	Mine        bool   `json:"mine"`
	CanDelete   bool   `json:"can_delete"`
	// Hearts are shown; thumbs-downs never are. They only fold away a comment that
	// many more people dislike than like (low_rated), so the app shows it collapsed.
	Likes    int64 `json:"likes"`
	MyVote   int   `json:"my_vote"`
	LowRated bool  `json:"low_rated"`
}

// viewer reads the signed-in person when there is one. Comments are public like the
// adverts, so a guest still sees them; signing in only adds "mine", delete rights and
// hiding people the viewer blocked. Writes always go through RequireAuth.
func (a *AdvertCommentController) viewer(c *fiber.Ctx) string {
	if id, _ := c.Locals("user_id").(string); id != "" {
		return id
	}
	header := c.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	claims, err := auth.Verify(strings.TrimPrefix(header, "Bearer "), a.jwtSecret)
	if err != nil || uuid.Validate(claims.UserID) != nil {
		return ""
	}
	return claims.UserID
}

func commentCursor(c *fiber.Ctx) (*time.Time, string, error) {
	raw := strings.TrimSpace(c.Query("cursor"))
	if raw == "" {
		return nil, "", nil
	}
	page, err := parseAdminPage(c)
	if err != nil || page.CursorTime == nil || uuid.Validate(page.CursorID) != nil {
		return nil, "", fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	return page.CursorTime, page.CursorID, nil
}

// The columns every list shares. $1 is the viewer (” for a guest).
const commentColumns = `c.id::text,c.user_id::text,COALESCE(u.full_name,'ATL member'),COALESCE(to_jsonb(u)->>'avatar_url',''),
 EXISTS(SELECT 1 FROM provider_members m WHERE m.user_id=c.user_id AND m.is_active AND m.provider_id=COALESCE(
  (SELECT p.provider_id FROM products p WHERE c.kind='product' AND p.id=c.listing_id),
  (SELECT l.provider_id FROM provider_listings l WHERE c.kind='service' AND l.id=c.listing_id),
  (SELECT e.provider_id FROM community_events e WHERE c.kind='event' AND e.id=c.listing_id))),
 c.body,COALESCE(r.full_name,''),c.replies,c.created_at,
 c.user_id::text=$1,
 c.user_id::text=$1 OR EXISTS(SELECT 1 FROM provider_members m WHERE $1<>'' AND m.user_id::text=$1 AND m.is_active AND m.provider_id=COALESCE(
  (SELECT p.provider_id FROM products p WHERE c.kind='product' AND p.id=c.listing_id),
  (SELECT l.provider_id FROM provider_listings l WHERE c.kind='service' AND l.id=c.listing_id),
  (SELECT e.provider_id FROM community_events e WHERE c.kind='event' AND e.id=c.listing_id))),
 c.likes,COALESCE((SELECT v.vote FROM advert_comment_votes v WHERE $1<>'' AND v.comment_id=c.id AND v.user_id::text=$1),0),
 c.dislikes>=` + commentLowRatedMin + ` AND c.dislikes>2*c.likes
 FROM advert_comments c JOIN users u ON u.id=c.user_id LEFT JOIN users r ON r.id=c.reply_to_user_id`

// Hide comments between people who blocked each other (either way).
const commentNotBlocked = ` AND ($1='' OR NOT EXISTS(SELECT 1 FROM social_blocks b WHERE (b.blocker_id::text=$1 AND b.blocked_id=c.user_id) OR (b.blocked_id::text=$1 AND b.blocker_id=c.user_id)))`

func scanComments(rows pgx.Rows, limit int) ([]advertComment, string, error) {
	defer rows.Close()
	items := []advertComment{}
	next := ""
	var lastAt time.Time
	for rows.Next() {
		var item advertComment
		var at time.Time
		if err := rows.Scan(&item.ID, &item.UserID, &item.Name, &item.AvatarURL, &item.IsCreator, &item.Body, &item.ReplyToName, &item.Replies, &at, &item.Mine, &item.CanDelete, &item.Likes, &item.MyVote, &item.LowRated); err != nil {
			return nil, "", err
		}
		if len(items) == limit {
			next = encodeAdminCursor(lastAt, items[len(items)-1].ID)
			break
		}
		item.CreatedAt = at.UTC().Format(time.RFC3339)
		lastAt = at
		items = append(items, item)
	}
	return items, next, rows.Err()
}

// List gives one page of comments on an advert, newest first, with the advert's total.
func (a *AdvertCommentController) List(c *fiber.Ctx) error {
	kind, id := c.Params("kind"), c.Params("id")
	if !advertKind(kind) || uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	at, cursorID, err := commentCursor(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), 4*time.Second)
	defer cancel()
	me := a.viewer(c)
	rows, err := a.db.Query(ctx, `SELECT `+commentColumns+`
 WHERE c.kind=$2 AND c.listing_id=$3::uuid AND c.parent_id IS NULL AND c.state='visible'`+commentNotBlocked+`
 AND ($4::timestamptz IS NULL OR (c.created_at,c.id)<($4,$5::uuid))
 ORDER BY c.created_at DESC,c.id DESC LIMIT $6`, me, kind, id, at, nullID(cursorID), commentPageSize+1)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Comments are not available right now")
	}
	items, next, err := scanComments(rows, commentPageSize)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Comments are not available right now")
	}
	var total int64
	_ = a.db.QueryRow(ctx, `SELECT COALESCE((SELECT comments FROM advert_reaction_counts WHERE kind=$1 AND listing_id=$2::uuid),0)`, kind, id).Scan(&total)
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"items": items, "next_cursor": next, "total": total})
}

// Replies gives one page of replies under a comment, oldest first.
func (a *AdvertCommentController) Replies(c *fiber.Ctx) error {
	parent := c.Params("comment_id")
	if uuid.Validate(parent) != nil {
		return fiber.ErrBadRequest
	}
	at, cursorID, err := commentCursor(c)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.Context(), 4*time.Second)
	defer cancel()
	rows, err := a.db.Query(ctx, `SELECT `+commentColumns+`
 WHERE c.parent_id=$2::uuid AND c.state='visible'`+commentNotBlocked+`
 AND ($3::timestamptz IS NULL OR (c.created_at,c.id)>($3,$4::uuid))
 ORDER BY c.created_at,c.id LIMIT $5`, a.viewer(c), parent, at, nullID(cursorID), commentPageSize+1)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Replies are not available right now")
	}
	items, next, err := scanComments(rows, commentPageSize)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Replies are not available right now")
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

// Create posts a comment, or a reply when reply_to names a comment on the same advert.
// A reply to a reply stays under the same top comment and names whom it answers.
func (a *AdvertCommentController) Create(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	kind, id := c.Params("kind"), c.Params("id")
	if !advertKind(kind) || uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var input struct {
		Body    string `json:"body"`
		ReplyTo string `json:"reply_to"`
	}
	if err := c.BodyParser(&input); err != nil {
		return fiber.ErrBadRequest
	}
	body := strings.TrimSpace(input.Body)
	if body == "" {
		return fiber.NewError(fiber.StatusBadRequest, "Write something first.")
	}
	if utf8.RuneCountInString(body) > commentMaxChars {
		return fiber.NewError(fiber.StatusBadRequest, "Comments can be up to 500 characters.")
	}
	ctx := c.Context()
	exists, err := a.reactions.listingExists(ctx, kind, id)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if !exists {
		return fiber.NewError(fiber.StatusNotFound, "This advert is no longer available")
	}
	var parent, replyTo *string
	if input.ReplyTo != "" {
		if uuid.Validate(input.ReplyTo) != nil {
			return fiber.ErrBadRequest
		}
		var root, author string
		err := a.db.QueryRow(ctx, `SELECT COALESCE(parent_id,id)::text,user_id::text FROM advert_comments WHERE id=$1::uuid AND kind=$2 AND listing_id=$3::uuid AND state='visible'`, input.ReplyTo, kind, id).Scan(&root, &author)
		if errors.Is(err, pgx.ErrNoRows) {
			return fiber.NewError(fiber.StatusNotFound, "That comment was removed.")
		}
		if err != nil {
			return fiber.ErrInternalServerError
		}
		var blocked bool
		if err := a.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social_blocks WHERE (blocker_id=$1::uuid AND blocked_id=$2::uuid) OR (blocker_id=$2::uuid AND blocked_id=$1::uuid))`, userID, author).Scan(&blocked); err != nil {
			return fiber.ErrInternalServerError
		}
		if blocked {
			return fiber.NewError(fiber.StatusForbidden, "You cannot reply to this person.")
		}
		parent = &root
		if author != userID {
			replyTo = &author
		}
	}
	var newID string
	if err := a.db.QueryRow(ctx, `INSERT INTO advert_comments(kind,listing_id,user_id,parent_id,reply_to_user_id,body) VALUES($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6) RETURNING id::text`, kind, id, userID, parent, replyTo, body).Scan(&newID); err != nil {
		return fiber.ErrInternalServerError
	}
	rows, err := a.db.Query(ctx, `SELECT `+commentColumns+` WHERE c.id=$2::uuid`, userID, newID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	items, _, err := scanComments(rows, 1)
	if err != nil || len(items) == 0 {
		return fiber.ErrInternalServerError
	}
	var total int64
	_ = a.db.QueryRow(ctx, `SELECT COALESCE((SELECT comments FROM advert_reaction_counts WHERE kind=$1 AND listing_id=$2::uuid),0)`, kind, id).Scan(&total)
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"comment": items[0], "total": total})
}

// Remove takes a comment down. The writer can remove their own; the business that
// owns the advert can remove any comment on it. Replies go with their comment.
func (a *AdvertCommentController) Remove(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	id := c.Params("comment_id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	tag, err := a.db.Exec(c.Context(), `WITH target AS (
 SELECT c.id FROM advert_comments c WHERE c.id=$1::uuid AND c.state='visible' AND (c.user_id=$2::uuid OR EXISTS(
  SELECT 1 FROM provider_members m WHERE m.user_id=$2::uuid AND m.is_active AND m.provider_id=COALESCE(
   (SELECT p.provider_id FROM products p WHERE c.kind='product' AND p.id=c.listing_id),
   (SELECT l.provider_id FROM provider_listings l WHERE c.kind='service' AND l.id=c.listing_id),
   (SELECT e.provider_id FROM community_events e WHERE c.kind='event' AND e.id=c.listing_id)))))
 UPDATE advert_comments SET state='removed',removed_reason=CASE WHEN user_id=$2::uuid THEN 'author' ELSE 'business' END
 WHERE state='visible' AND (id IN (SELECT id FROM target) OR parent_id IN (SELECT id FROM target))`, id, userID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusNotFound, "That comment is already gone.")
	}
	return c.JSON(fiber.Map{"removed": true})
}

// Report records a report (once per person). After three different people report a
// comment it is hidden at once; the reports stay for the team to review.
func (a *AdvertCommentController) Report(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	id := c.Params("comment_id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var input struct {
		Reason string `json:"reason"`
	}
	_ = c.BodyParser(&input)
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "Reported from the app"
	}
	if utf8.RuneCountInString(reason) > 300 {
		reason = string([]rune(reason)[:300])
	}
	ctx := c.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(ctx)
	var author string
	if err := tx.QueryRow(ctx, `SELECT user_id::text FROM advert_comments WHERE id=$1::uuid FOR UPDATE`, id).Scan(&author); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fiber.NewError(fiber.StatusNotFound, "That comment is already gone.")
		}
		return fiber.ErrInternalServerError
	}
	if author == userID {
		return fiber.NewError(fiber.StatusBadRequest, "You cannot report your own comment.")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO advert_comment_reports(comment_id,reporter_user_id,reason) VALUES($1::uuid,$2::uuid,$3) ON CONFLICT DO NOTHING`, id, userID, reason); err != nil {
		return fiber.ErrInternalServerError
	}
	// A hidden comment takes its replies with it, so the count matches what people see.
	if _, err := tx.Exec(ctx, `UPDATE advert_comments SET state='removed',removed_reason=CASE WHEN id=$1::uuid THEN 'reports' ELSE 'parent_removed' END
 WHERE state='visible' AND (id=$1::uuid OR parent_id=$1::uuid) AND (SELECT count(*) FROM advert_comment_reports WHERE comment_id=$1::uuid)>=$2
 AND EXISTS(SELECT 1 FROM advert_comments WHERE id=$1::uuid AND state='visible')`, id, commentHideAtReports); err != nil {
		return fiber.ErrInternalServerError
	}
	if err := tx.Commit(ctx); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"reported": true})
}

// Vote gives a comment a heart (1), a thumbs-down (-1) or takes the vote back (0).
// One vote per person; your own comments cannot be voted on.
func (a *AdvertCommentController) Vote(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	id := c.Params("comment_id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var input struct {
		Vote int `json:"vote"`
	}
	if err := c.BodyParser(&input); err != nil || input.Vote < -1 || input.Vote > 1 {
		return fiber.ErrBadRequest
	}
	ctx := c.Context()
	var author string
	err := a.db.QueryRow(ctx, `SELECT user_id::text FROM advert_comments WHERE id=$1::uuid AND state='visible'`, id).Scan(&author)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "That comment was removed.")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if author == userID && input.Vote != 0 {
		return fiber.NewError(fiber.StatusBadRequest, "You cannot vote on your own comment.")
	}
	if input.Vote == 0 {
		_, err = a.db.Exec(ctx, `DELETE FROM advert_comment_votes WHERE comment_id=$1::uuid AND user_id=$2::uuid`, id, userID)
	} else {
		_, err = a.db.Exec(ctx, `INSERT INTO advert_comment_votes(comment_id,user_id,vote) VALUES($1::uuid,$2::uuid,$3)
 ON CONFLICT(comment_id,user_id) DO UPDATE SET vote=EXCLUDED.vote WHERE advert_comment_votes.vote<>EXCLUDED.vote`, id, userID, input.Vote)
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	var likes int64
	_ = a.db.QueryRow(ctx, `SELECT likes FROM advert_comments WHERE id=$1::uuid`, id).Scan(&likes)
	return c.JSON(fiber.Map{"likes": likes, "my_vote": input.Vote})
}
