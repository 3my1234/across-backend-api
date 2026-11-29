package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"across/backend/internal/config"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Chat safety: report a person from a chat, and ask the assistant to look at one message
// for scam signs. A report only counts towards the automatic hold when the reported
// person had written in that chat (see migration 134).
type SafetyController struct {
	db     *pgxpool.Pool
	market *ProviderMarketplaceController
	ai     safetyAssistant
	daily  int
	total  int
}

func NewSafetyController(db *pgxpool.Pool, cfg config.Config) *SafetyController {
	daily := cfg.SafetyChecksDaily
	if daily <= 0 {
		daily = 10
	}
	total := cfg.SafetyChecksTotal
	if total <= 0 {
		total = 300
	}
	return &SafetyController{db: db, market: NewProviderMarketplaceController(db, cfg), ai: newClaudeSafetyAssistant(cfg), daily: daily, total: total}
}

type safetyParty struct {
	reported  string // the other person (the business owner when a customer reports a business)
	asker     string // "customer", "provider" or "member"
	otherRole string
	counts    bool // the reported person wrote in this chat
}

// conversationParty finds who the other person is, and refuses anyone who is not in the chat.
func (s *SafetyController) conversationParty(ctx context.Context, source, conversation, actor, message string) (safetyParty, error) {
	var party safetyParty
	switch source {
	case "marketplace":
		var buyer, owner string
		var member bool
		err := s.db.QueryRow(ctx, `SELECT c.user_id::text,o.owner_user_id::text,EXISTS(SELECT 1 FROM provider_members m WHERE m.provider_id=c.provider_id AND m.user_id=$2::uuid AND m.is_active)
 FROM provider_conversations c JOIN provider_organizations o ON o.id=c.provider_id WHERE c.id=$1::uuid`, conversation, actor).Scan(&buyer, &owner, &member)
		if errors.Is(err, pgx.ErrNoRows) {
			return party, fiber.ErrNotFound
		}
		if err != nil {
			return party, err
		}
		switch {
		case actor == buyer:
			party = safetyParty{reported: owner, asker: "customer", otherRole: "business"}
			err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM provider_conversation_messages WHERE conversation_id=$1::uuid AND sender_type='provider')`, conversation).Scan(&party.counts)
		case member || actor == owner:
			party = safetyParty{reported: buyer, asker: "provider", otherRole: "customer"}
			err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM provider_conversation_messages WHERE conversation_id=$1::uuid AND sender_type='buyer')`, conversation).Scan(&party.counts)
		default:
			return party, fiber.ErrForbidden
		}
		return party, err
	case "chat":
		var kind, low, high string
		var inRoom bool
		err := s.db.QueryRow(ctx, `SELECT r.kind,COALESCE(r.direct_low::text,''),COALESCE(r.direct_high::text,''),
 (r.owner_user_id=$2::uuid OR EXISTS(SELECT 1 FROM chat_participants p WHERE p.room_id=r.id AND p.user_id=$2::uuid AND p.state='active'))
 FROM chat_rooms r WHERE r.id=$1::uuid`, conversation, actor).Scan(&kind, &low, &high, &inRoom)
		if errors.Is(err, pgx.ErrNoRows) {
			return party, fiber.ErrNotFound
		}
		if err != nil {
			return party, err
		}
		if !inRoom {
			return party, fiber.ErrForbidden
		}
		party = safetyParty{asker: "member", otherRole: "member"}
		if message != "" { // Town Hall: the person who wrote that message
			err = s.db.QueryRow(ctx, `SELECT sender_user_id::text FROM chat_messages WHERE id=$1::uuid AND room_id=$2::uuid`, message, conversation).Scan(&party.reported)
			if errors.Is(err, pgx.ErrNoRows) {
				return party, fiber.NewError(404, "We could not find that message.")
			}
		} else if kind == "direct" {
			party.reported = low
			if low == actor {
				party.reported = high
			}
		} else {
			return party, fiber.NewError(422, "Press and hold the message from the person you want to report.")
		}
		if err == nil {
			err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM chat_messages WHERE room_id=$1::uuid AND sender_user_id=$2::uuid)`, conversation, party.reported).Scan(&party.counts)
		}
		return party, err
	}
	return party, fiber.NewError(400, "Unknown chat")
}

type safetyRequest struct {
	Source         string `json:"source"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Reason         string `json:"reason"`
}

func (r *safetyRequest) parse(c *fiber.Ctx, needMessage bool) error {
	if c.BodyParser(r) != nil {
		return fiber.NewError(400, "Invalid request")
	}
	if _, err := uuid.Parse(r.ConversationID); err != nil || (r.Source != "marketplace" && r.Source != "chat") {
		return fiber.NewError(400, "Invalid chat")
	}
	if r.MessageID != "" || needMessage {
		if _, err := uuid.Parse(r.MessageID); err != nil {
			return fiber.NewError(400, "Invalid message")
		}
	}
	return nil
}

// POST /safety/reports
func (s *SafetyController) Report(c *fiber.Ctx) error {
	var input safetyRequest
	if err := input.parse(c, false); err != nil {
		return err
	}
	reason := strings.TrimSpace(input.Reason)
	if n := len([]rune(reason)); n < 3 || n > 1000 {
		return fiber.NewError(422, "Tell us what happened in a few words (up to 1000 characters).")
	}
	actor := communityActor(c)
	party, err := s.conversationParty(c.Context(), input.Source, input.ConversationID, actor, input.MessageID)
	if err != nil {
		return err
	}
	if party.reported == "" || party.reported == actor {
		return fiber.NewError(422, "You cannot report yourself.")
	}
	tag, err := s.db.Exec(c.Context(), `INSERT INTO user_reports(reporter_user_id,reported_user_id,source,conversation_id,message_id,reason,counts)
 VALUES($1::uuid,$2::uuid,$3,$4::uuid,NULLIF($5,'')::uuid,$6,$7) ON CONFLICT DO NOTHING`, actor, party.reported, input.Source, input.ConversationID, input.MessageID, reason, party.counts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return c.JSON(fiber.Map{"message": "You already reported this person. Our team has it."})
	}
	return c.Status(201).JSON(fiber.Map{"message": "Thank you. Our team will look at this. You can also block this person."})
}

// GET /safety/status: whether this account is on hold, and checks left today.
func (s *SafetyController) Status(c *fiber.Ctx) error {
	var held bool
	var used int
	err := s.db.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM user_safety_holds WHERE user_id=$1::uuid AND cleared_at IS NULL),
 (SELECT count(*) FROM safety_checks WHERE user_id=$1::uuid AND created_at>now()-interval '24 hours')`, communityActor(c)).Scan(&held, &used)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"held": held, "checks_left": max(0, s.daily-used), "checks_available": s.ai != nil})
}

type chatLine struct {
	mine  bool
	body  string
	media []string
	at    time.Time
}

// POST /safety/check: look at one message someone else sent, with a few earlier lines.
func (s *SafetyController) Check(c *fiber.Ctx) error {
	var input safetyRequest
	if err := input.parse(c, true); err != nil {
		return err
	}
	ctx, actor := c.Context(), communityActor(c)
	party, err := s.conversationParty(ctx, input.Source, input.ConversationID, actor, input.MessageID)
	if err != nil {
		return err
	}
	// Customers always have the check. A business answering its customers needs a paid plan.
	if party.asker == "provider" {
		var paid bool
		if err = s.db.QueryRow(ctx, `SELECT COALESCE(i.paid_active,false) FROM provider_conversations c LEFT JOIN provider_public_identity i ON i.provider_id=c.provider_id WHERE c.id=$1::uuid`, input.ConversationID).Scan(&paid); err != nil {
			return err
		}
		if !paid {
			return fiber.NewError(403, "The safety check comes with paid plans. Choose a plan in My plan (pay or stop) to use it.")
		}
	}
	var cached []byte
	if err = s.db.QueryRow(ctx, `SELECT result FROM safety_checks WHERE user_id=$1::uuid AND source=$2 AND message_id=$3::uuid`, actor, input.Source, input.MessageID).Scan(&cached); err == nil {
		return c.Type("json").Send(cached)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if s.ai == nil {
		return fiber.NewError(503, "The safety check is not switched on yet. For now: do not pay before you see what you are buying, and confirm money in your own bank app.")
	}
	lines, target, err := s.recentLines(ctx, input.Source, input.ConversationID, input.MessageID, actor)
	if err != nil {
		return err
	}
	if target.mine {
		return fiber.NewError(422, "You can check messages other people send you.")
	}
	var used, everyone int
	if err = s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE user_id=$1::uuid),count(*) FROM safety_checks WHERE created_at>now()-interval '24 hours'`, actor).Scan(&used, &everyone); err != nil {
		return err
	}
	if used >= s.daily {
		return fiber.NewError(429, "You have used today's safety checks. You can check more messages tomorrow.")
	}
	if s.total > 0 && everyone >= s.total {
		return fiber.NewError(429, "The safety check has reached today's limit for everyone. Please try again tomorrow. Until then: do not pay before you see what you are buying.")
	}
	images := make([]safetyImage, 0, 2)
	for _, url := range s.market.chatMediaURLs(target.media) {
		if len(images) == 2 {
			break
		}
		if img, imgErr := downloadSafetyImage(ctx, url); imgErr == nil {
			images = append(images, img)
		}
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	result, err := s.ai.Check(checkCtx, safetyInput{Asker: party.asker, Other: party.otherRole, Earlier: lines, Message: target.body, Images: images})
	if err != nil {
		return fiber.NewError(503, "The safety check is busy. Please try again in a minute.")
	}
	raw, _ := json.Marshal(result)
	if _, err = s.db.Exec(ctx, `INSERT INTO safety_checks(user_id,source,message_id,result) VALUES($1::uuid,$2,$3::uuid,$4) ON CONFLICT DO NOTHING`, actor, input.Source, input.MessageID, raw); err != nil {
		return err
	}
	return c.Type("json").Send(raw)
}

// recentLines returns up to 8 earlier text lines and the message to check.
func (s *SafetyController) recentLines(ctx context.Context, source, conversation, message, actor string) ([]chatLine, chatLine, error) {
	var target chatLine
	query := `SELECT sender_user_id::text=$3, body, media_keys, created_at FROM chat_messages WHERE room_id=$1::uuid AND id=$2::uuid`
	earlier := `SELECT sender_user_id::text=$3, body FROM chat_messages WHERE room_id=$1::uuid AND created_at<$2 ORDER BY created_at DESC LIMIT 8`
	if source == "marketplace" {
		// A provider's staff all count as "you" when the asker is on the business side.
		query = `SELECT (m.sender_user_id::text=$3 OR (m.sender_type='provider' AND EXISTS(SELECT 1 FROM provider_conversations c JOIN provider_members pm ON pm.provider_id=c.provider_id WHERE c.id=m.conversation_id AND pm.user_id=$3::uuid AND pm.is_active))), m.body, m.media_keys, m.created_at
 FROM provider_conversation_messages m WHERE m.conversation_id=$1::uuid AND m.id=$2::uuid`
		earlier = `SELECT (m.sender_user_id::text=$3 OR (m.sender_type='provider' AND EXISTS(SELECT 1 FROM provider_conversations c JOIN provider_members pm ON pm.provider_id=c.provider_id WHERE c.id=m.conversation_id AND pm.user_id=$3::uuid AND pm.is_active))), m.body
 FROM provider_conversation_messages m WHERE m.conversation_id=$1::uuid AND m.created_at<$2 ORDER BY m.created_at DESC LIMIT 8`
	}
	err := s.db.QueryRow(ctx, query, conversation, message, actor).Scan(&target.mine, &target.body, &target.media, &target.at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, target, fiber.NewError(404, "We could not find that message.")
	}
	if err != nil {
		return nil, target, err
	}
	rows, err := s.db.Query(ctx, earlier, conversation, target.at, actor)
	if err != nil {
		return nil, target, err
	}
	defer rows.Close()
	var lines []chatLine
	for rows.Next() {
		var line chatLine
		if err = rows.Scan(&line.mine, &line.body); err != nil {
			return nil, target, err
		}
		lines = append([]chatLine{line}, lines...)
	}
	return lines, target, rows.Err()
}

// GET /admin/safety/holds: accounts on hold, newest first, with the reports behind each.
func (s *SafetyController) AdminHolds(c *fiber.Ctx) error {
	rows, err := s.db.Query(c.Context(), `SELECT h.user_id::text,COALESCE(u.full_name,''),COALESCE(u.email::text,''),COALESCE(u.phone,''),h.reason,h.reporters,h.created_at,
 COALESCE((SELECT jsonb_agg(jsonb_build_object('reason',r.reason,'source',r.source,'conversation_id',r.conversation_id,'counts',r.counts,'created_at',r.created_at) ORDER BY r.created_at DESC)
  FROM user_reports r WHERE r.reported_user_id=h.user_id AND r.created_at>now()-interval '60 days'),'[]'),
 COALESCE((SELECT jsonb_agg(jsonb_build_object('id',o.id,'name',o.business_name)) FROM provider_organizations o WHERE o.owner_user_id=h.user_id),'[]')
 FROM user_safety_holds h JOIN users u ON u.id=h.user_id WHERE h.cleared_at IS NULL ORDER BY h.created_at DESC LIMIT 200`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []fiber.Map{}
	for rows.Next() {
		var id, name, email, phone, reason string
		var reporters int
		var created time.Time
		var reports, businesses json.RawMessage
		if err = rows.Scan(&id, &name, &email, &phone, &reason, &reporters, &created, &reports, &businesses); err != nil {
			return err
		}
		items = append(items, fiber.Map{"user_id": id, "name": name, "email": email, "phone": phone, "reason": reason, "reporters": reporters, "created_at": created, "reports": reports, "businesses": businesses})
	}
	return c.JSON(fiber.Map{"items": items})
}

// POST /admin/safety/holds/:user_id/clear {note}: the team checked and the account may continue.
func (s *SafetyController) AdminClearHold(c *fiber.Ctx) error {
	id, err := communityID(c, "user_id")
	if err != nil {
		return err
	}
	var input struct {
		Note string `json:"note"`
	}
	_ = c.BodyParser(&input)
	admin, _ := c.Locals("admin_id").(string)
	tag, err := s.db.Exec(c.Context(), `UPDATE user_safety_holds SET cleared_at=now(),cleared_by=NULLIF($2,'')::uuid,cleared_note=left($3,1000) WHERE user_id=$1::uuid AND cleared_at IS NULL`, id, admin, strings.TrimSpace(input.Note))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(404, "This account is not on hold.")
	}
	return c.JSON(fiber.Map{"message": "The account can use ATL again."})
}
