-- Airlines sell tickets only through IATA-accredited agents, so IATA accreditation
-- joins the papers a flight seller must have approved (no expiry date is asked: many
-- IATA certificates do not print one; the team checks it is current when reviewing).
-- Routes from sellers without it stop showing (checked on read); nothing is deleted.
CREATE OR REPLACE FUNCTION flight_required_documents() RETURNS TABLE(document_type text, requires_expiry boolean)
LANGUAGE sql IMMUTABLE AS $$
 VALUES ('government_id', false), ('cac_certificate', false), ('ncaa_licence', true), ('iata_certificate', false);
$$;

CREATE OR REPLACE FUNCTION enforce_flight_documents() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME = 'provider_organizations' THEN
  IF NEW.is_flight_seller AND NEW.verification_status = 'approved'
   AND (TG_OP = 'INSERT' OR OLD.verification_status IS DISTINCT FROM 'approved')
   AND NOT flight_documents_approved(NEW.id) THEN
   RAISE EXCEPTION 'Flight seller verification requires an approved government ID, CAC certificate, current NCAA licence and IATA accreditation.' USING ERRCODE = '23514';
  END IF;
 ELSIF NEW.status = 'approved' AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'approved')
  AND (NEW.category || ' ' || NEW.title) ~* '(^|[^a-z])(flights?|airlines?|airways|air tickets?|travel agenc(y|ies))([^a-z]|$)'
  AND NOT EXISTS (SELECT 1 FROM provider_organizations p WHERE p.id = NEW.provider_id AND p.is_flight_seller AND flight_documents_approved(p.id)) THEN
  RAISE EXCEPTION 'Flight seller verification is needed before a flight listing can be approved: the business must turn on "I sell flight tickets" and have an approved government ID, CAC certificate, current NCAA licence and IATA accreditation.' USING ERRCODE = '23514';
 END IF;
 RETURN NEW;
END $$;
