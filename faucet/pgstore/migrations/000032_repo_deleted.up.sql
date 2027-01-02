-- When GitHub's repository event said that the repository was deleted. A
-- subscription that holds its ID takes the repository that has its name by now.
ALTER TABLE faucet_repos ADD COLUMN deleted_at timestamptz;
