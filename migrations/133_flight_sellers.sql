-- Flight sellers (travel agencies and airlines) are checked like drivers: an owner ID,
-- the CAC business registration and a current NCAA licence (an airline uploads its NCAA
-- Air Operator Certificate in the same slot). IATA and NANTA papers are optional.
-- Additive only: no existing account, listing, route or document is changed. Flight
-- routes from providers without approved papers simply stop showing (checked on read).
ALTER TABLE provider_organizations ADD COLUMN is_flight_seller boolean NOT NULL DEFAULT false;

CREATE FUNCTION flight_required_documents() RETURNS TABLE(document_type text, requires_expiry boolean)
LANGUAGE sql IMMUTABLE AS $$
 VALUES ('government_id', false), ('cac_certificate', false), ('ncaa_licence', true);
$$;

CREATE FUNCTION flight_documents_approved(provider uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS (
  SELECT 1 FROM flight_required_documents() r LEFT JOIN LATERAL (
   SELECT d.status, d.expires_on FROM provider_verification_documents d
   WHERE d.provider_id = provider AND d.document_type = r.document_type
   ORDER BY d.created_at DESC, d.id DESC LIMIT 1
  ) latest ON true
  WHERE latest.status IS DISTINCT FROM 'approved'
   OR (r.requires_expiry AND latest.expires_on IS NULL)
   OR latest.expires_on < CURRENT_DATE);
$$;

-- Approval is blocked until the papers are approved. Later uploads, expiry and
-- rejection are enforced on read (flight search, menus and cards), not by edits here.
CREATE FUNCTION enforce_flight_documents() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME = 'provider_organizations' THEN
  IF NEW.is_flight_seller AND NEW.verification_status = 'approved'
   AND (TG_OP = 'INSERT' OR OLD.verification_status IS DISTINCT FROM 'approved')
   AND NOT flight_documents_approved(NEW.id) THEN
   RAISE EXCEPTION 'Flight seller verification requires an approved government ID, CAC certificate and current NCAA licence.' USING ERRCODE = '23514';
  END IF;
 ELSIF NEW.status = 'approved' AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'approved')
  AND (NEW.category || ' ' || NEW.title) ~* '(^|[^a-z])(flights?|airlines?|airways|air tickets?|travel agenc(y|ies))([^a-z]|$)'
  AND NOT EXISTS (SELECT 1 FROM provider_organizations p WHERE p.id = NEW.provider_id AND p.is_flight_seller AND flight_documents_approved(p.id)) THEN
  RAISE EXCEPTION 'Flight seller verification is needed before a flight listing can be approved: the business must turn on "I sell flight tickets" and have an approved government ID, CAC certificate and current NCAA licence.' USING ERRCODE = '23514';
 END IF;
 RETURN NEW;
END $$;

CREATE TRIGGER flight_seller_documents BEFORE INSERT OR UPDATE OF verification_status, is_flight_seller ON provider_organizations
 FOR EACH ROW EXECUTE FUNCTION enforce_flight_documents();
CREATE TRIGGER flight_listing_documents BEFORE INSERT OR UPDATE OF status, category, title ON provider_listings
 FOR EACH ROW EXECUTE FUNCTION enforce_flight_documents();
