ALTER TABLE connections ADD COLUMN webhook_secret bytea; -- AES-GCM ciphertext, never plaintext; NULL = no webhook
ALTER TABLE connections ADD COLUMN webhook_key_id text NOT NULL DEFAULT '';
ALTER TABLE connections ADD COLUMN webhook_last_received_at timestamptz;
