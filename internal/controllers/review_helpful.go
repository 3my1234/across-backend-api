package controllers

import (
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxReviewPhotos = 4

// reviewPhotos keeps only photos the reviewer uploaded through the app's review
// upload (user-uploads/buyer/<user>/reviews/...). Any other link is refused.
func reviewPhotos(userID string, urls []string) ([]string, error) {
	clean := make([]string, 0, len(urls))
	seen := map[string]bool{}
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || strings.Contains(raw, "..") {
			return nil, fiber.NewError(fiber.StatusUnprocessableEntity, "Add photos with the Add photo button")
		}
		path, err := url.PathUnescape(parsed.EscapedPath())
		if err != nil || !strings.Contains(path, "/user-uploads/buyer/"+userID+"/reviews/") {
			return nil, fiber.NewError(fiber.StatusUnprocessableEntity, "Add photos with the Add photo button")
		}
		seen[raw] = true
		clean = append(clean, raw)
	}
	if len(clean) > maxReviewPhotos {
		return nil, fiber.NewError(fiber.StatusUnprocessableEntity, "You can add up to 4 photos")
	}
	return clean, nil
}

type ReviewHelpfulController struct{ db *pgxpool.Pool }

func NewReviewHelpfulController(db *pgxpool.Pool) *ReviewHelpfulController {
	return &ReviewHelpfulController{db: db}
}

func helpfulKind(c *fiber.Ctx) (string, string, error) {
	kind, id := c.Params("kind"), c.Params("review_id")
	if (kind != "product" && kind != "service") || uuid.Validate(id) != nil {
		return "", "", fiber.ErrBadRequest
	}
	return kind, id, nil
}

// reviewAuthor returns the review's author, or "" if it does not exist.
func (h *ReviewHelpfulController) reviewAuthor(c *fiber.Ctx, kind, id string) (string, error) {
	query := `SELECT user_id::text FROM reviews WHERE id=$1::uuid`
	if kind == "service" {
		query = `SELECT user_id::text FROM provider_listing_reviews WHERE id=$1::uuid`
	}
	var author string
	err := h.db.QueryRow(c.Context(), query, id).Scan(&author)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return author, err
}

func (h *ReviewHelpfulController) count(c *fiber.Ctx, kind, id string) (int, error) {
	var n int
	err := h.db.QueryRow(c.Context(), `SELECT count(*) FROM review_helpful_votes WHERE review_kind=$1 AND review_id=$2::uuid`, kind, id).Scan(&n)
	return n, err
}

// Mark marks a review as helpful once per person; Unmark takes it back.
func (h *ReviewHelpfulController) Mark(c *fiber.Ctx) error { return h.set(c, true) }
func (h *ReviewHelpfulController) Unmark(c *fiber.Ctx) error { return h.set(c, false) }

func (h *ReviewHelpfulController) set(c *fiber.Ctx, helpful bool) error {
	userID, _ := c.Locals("user_id").(string)
	kind, id, err := helpfulKind(c)
	if err != nil {
		return err
	}
	author, err := h.reviewAuthor(c, kind, id)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if author == "" {
		return fiber.NewError(fiber.StatusNotFound, "This review was removed")
	}
	if author == userID {
		return fiber.NewError(fiber.StatusForbidden, "You cannot mark your own review as helpful")
	}
	if helpful {
		_, err = h.db.Exec(c.Context(), `INSERT INTO review_helpful_votes(review_kind,review_id,user_id) VALUES($1,$2::uuid,$3::uuid) ON CONFLICT DO NOTHING`, kind, id, userID)
	} else {
		_, err = h.db.Exec(c.Context(), `DELETE FROM review_helpful_votes WHERE review_kind=$1 AND review_id=$2::uuid AND user_id=$3::uuid`, kind, id, userID)
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	n, err := h.count(c, kind, id)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"helpful": helpful, "helpful_count": n})
}

// Mine lists which of the given reviews the signed-in person marked helpful.
func (h *ReviewHelpfulController) Mine(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	kind := c.Query("kind")
	if kind != "product" && kind != "service" {
		return fiber.ErrBadRequest
	}
	ids := []string{}
	for _, id := range strings.Split(c.Query("ids"), ",") {
		if id = strings.TrimSpace(id); uuid.Validate(id) == nil {
			ids = append(ids, id)
		}
		if len(ids) == 50 {
			break
		}
	}
	marked := []string{}
	if len(ids) > 0 {
		rows, err := h.db.Query(c.Context(), `SELECT review_id::text FROM review_helpful_votes WHERE review_kind=$1 AND user_id=$2::uuid AND review_id=ANY($3::uuid[])`, kind, userID, ids)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				marked = append(marked, id)
			}
		}
	}
	return c.JSON(fiber.Map{"items": marked})
}
