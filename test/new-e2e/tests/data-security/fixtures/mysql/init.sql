CREATE TABLE accounts (
  id INT PRIMARY KEY,
  owner VARCHAR(64) NOT NULL
);

INSERT INTO accounts (id, owner)
WITH RECURSIVE seq (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 200)
SELECT n, CONCAT('owner_', n) FROM seq;

CREATE USER 'e2e_tls'@'%' IDENTIFIED BY 'e2e_tls_pw' REQUIRE SUBJECT '/CN=e2e-tls-client';
GRANT SELECT ON labdb.* TO 'e2e_tls'@'%';
