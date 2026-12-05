-- Salary categories are a setting, not a name match, so shops can name them
-- anything (any language). Existing "...salar..." categories keep working.
ALTER TABLE expense_categories ADD COLUMN is_salary boolean NOT NULL DEFAULT false;
UPDATE expense_categories SET is_salary = true WHERE name ~* 'salar';

-- Generic defaults for new shops; Salaries is marked as the salary category.
CREATE OR REPLACE FUNCTION create_shop(owner_phone text, shop_name text) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE uid uuid; sid uuid;
BEGIN
    SELECT id INTO STRICT uid FROM users WHERE phone = owner_phone;
    INSERT INTO shops (name) VALUES (shop_name) RETURNING id INTO sid;
    INSERT INTO shop_members (shop_id, user_id, role) VALUES (sid, uid, 'owner');
    INSERT INTO expense_categories (shop_id, name, is_default, is_salary, sort_order)
        SELECT sid, n, true, n = 'Salaries', i FROM unnest(ARRAY['Stock', 'Rent', 'Utilities', 'Salaries']) WITH ORDINALITY AS t(n, i);
    UPDATE users SET default_shop_id = sid WHERE id = uid AND default_shop_id IS NULL;
    RETURN sid;
END $$;
