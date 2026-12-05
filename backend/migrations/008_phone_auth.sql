-- Phone-only, admin-managed accounts. Firebase verifies the number; users.phone
-- is the allowlist. Users, shops and memberships are created by the admin in SQL.
DELETE FROM sessions; -- everyone signs in again with OTP
DROP TABLE password_reset_tokens;
DROP INDEX users_email_key;
ALTER TABLE users
    DROP COLUMN email,
    DROP COLUMN password_hash,
    ADD COLUMN phone text UNIQUE CHECK (phone ~ '^\+[1-9][0-9]{7,14}$'); -- E.164; NULL = cannot sign in

-- create_shop('+919876543210', 'Shop name'): shop + owner membership + default
-- expense categories. Partners are added from the app.
CREATE FUNCTION create_shop(owner_phone text, shop_name text) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE uid uuid; sid uuid;
BEGIN
    SELECT id INTO STRICT uid FROM users WHERE phone = owner_phone;
    INSERT INTO shops (name) VALUES (shop_name) RETURNING id INTO sid;
    INSERT INTO shop_members (shop_id, user_id, role) VALUES (sid, uid, 'owner');
    INSERT INTO expense_categories (shop_id, name, is_default, sort_order)
        SELECT sid, n, true, i FROM unnest(ARRAY['Shop Stock', 'Shop Utilities', 'Salaries', 'Advance']) WITH ORDINALITY AS t(n, i);
    UPDATE users SET default_shop_id = sid WHERE id = uid AND default_shop_id IS NULL;
    RETURN sid;
END $$;
