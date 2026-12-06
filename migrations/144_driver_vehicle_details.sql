-- What customers need to recognise a driver's vehicle and know whether their load fits:
-- type, make and model, colour and plate number. Checked by an admin against the
-- vehicle and plate photos; customers only see approved details. Additive only.
CREATE TABLE IF NOT EXISTS driver_vehicle_details (
 provider_id uuid PRIMARY KEY REFERENCES provider_organizations(id) ON DELETE CASCADE,
 vehicle_type text NOT NULL CHECK (vehicle_type IN ('saloon','suv','minivan','pickup','tricycle','motorcycle')),
 make_model text NOT NULL CHECK (length(btrim(make_model)) BETWEEN 2 AND 60),
 colour text NOT NULL CHECK (length(btrim(colour)) BETWEEN 2 AND 30),
 plate_number text NOT NULL CHECK (plate_number ~ '^[A-Z0-9][A-Z0-9 -]{2,13}[A-Z0-9]$'),
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected')),
 review_notes text NOT NULL DEFAULT '',
 updated_at timestamptz NOT NULL DEFAULT now(),
 reviewed_at timestamptz,
 reviewed_by uuid
);
CREATE INDEX IF NOT EXISTS driver_vehicle_details_pending ON driver_vehicle_details(updated_at) WHERE status='pending';

-- Drivers already approved before this existed keep going online while they are asked
-- to add their details. Every other driver adds them before going online.
CREATE TABLE IF NOT EXISTS driver_vehicle_grace (
 provider_id uuid PRIMARY KEY REFERENCES provider_organizations(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO driver_vehicle_grace(provider_id)
 SELECT p.id FROM provider_organizations p
 WHERE EXISTS(SELECT 1 FROM provider_verification_documents d WHERE d.provider_id=p.id AND d.document_type='driver_vehicle' AND d.status='approved')
 AND driver_documents_approved(p.id)
ON CONFLICT DO NOTHING;
