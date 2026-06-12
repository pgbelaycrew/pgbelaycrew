-- Tiny demo workload so backups have content to capture and restores have
-- something observable to assert against.

CREATE DATABASE workload;

\c workload

CREATE TABLE customers (
    id           SERIAL PRIMARY KEY,
    name         TEXT NOT NULL,
    email        TEXT NOT NULL UNIQUE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE orders (
    id           SERIAL PRIMARY KEY,
    customer_id  INT NOT NULL REFERENCES customers(id),
    amount_cents INT NOT NULL,
    placed_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO customers (name, email) VALUES
    ('Alice Aragon',  'alice@example.com'),
    ('Bob Bjornson',  'bob@example.com'),
    ('Cara Carrasco', 'cara@example.com');

INSERT INTO orders (customer_id, amount_cents) VALUES
    (1, 1999),
    (1, 4250),
    (2,  799),
    (3, 12000);
