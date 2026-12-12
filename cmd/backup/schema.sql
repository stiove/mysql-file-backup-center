-- 文件目录使用稳定的来源编号，只有带 MySQL 的来源需要复制槽位。
CREATE TABLE IF NOT EXISTS servers (
  id INT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  name VARCHAR(100) NOT NULL,
  platform ENUM('linux','windows','mysql') NOT NULL DEFAULT 'linux',
  replica_slot TINYINT UNSIGNED NULL UNIQUE,
  ssh_host VARCHAR(255) NOT NULL,
  ssh_port SMALLINT UNSIGNED NOT NULL,
  ssh_user VARCHAR(100) NOT NULL,
  ssh_fingerprint VARCHAR(100) NOT NULL,
  mysql_host VARCHAR(255) NOT NULL,
  mysql_port SMALLINT UNSIGNED NOT NULL,
  mysql_user VARCHAR(100) NOT NULL,
  sealed_credentials BLOB NOT NULL,
  desired_databases JSON NOT NULL DEFAULT (JSON_ARRAY()),
  active_databases JSON NOT NULL DEFAULT (JSON_ARRAY()),
  bank ENUM('','a','b') NOT NULL DEFAULT '',
  state ENUM('idle','queued','initializing','retry','running') NOT NULL DEFAULT 'idle',
  scheduled_at DATETIME NULL,
  last_error TEXT NOT NULL DEFAULT (''),
  retiring_bank ENUM('','a','b') NOT NULL DEFAULT '',
  UNIQUE KEY (name)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin;

-- 每个备份目录使用稳定的数字身份。变更策略沿用归档历史。
CREATE TABLE IF NOT EXISTS policies (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  server_id INT NOT NULL,
  name VARCHAR(100) NOT NULL,
  remote_root TEXT NOT NULL,
  mode ENUM('limited','night') NOT NULL,
  speed_kib INT NOT NULL,
  interval_minutes INT NOT NULL,
  state ENUM('idle','running','retry','paused','scheduled') NOT NULL DEFAULT 'scheduled',
  last_error TEXT NOT NULL DEFAULT (''),
  last_scan_at DATETIME NULL,
  next_run_at DATETIME NOT NULL,
  UNIQUE KEY (server_id,name),
  FOREIGN KEY (server_id) REFERENCES servers(id)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin;

-- 使用路径哈希作为索引键，仍保存原始相对路径用于查找。
CREATE TABLE IF NOT EXISTS archived_files (
  id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  policy_id BIGINT NOT NULL,
  path_hash BINARY(32) NOT NULL,
  relative_path TEXT NOT NULL,
  local_relative_path TEXT NULL,
  local_path_hash BINARY(32) GENERATED ALWAYS AS
    (UNHEX(SHA2(UPPER(COALESCE(local_relative_path,relative_path)),256))) VIRTUAL,
  size BIGINT NOT NULL,
  modified_at DATETIME NOT NULL,
  sha256 CHAR(64) NOT NULL,
  archived_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE KEY (policy_id,path_hash),
  KEY idx_archive_local_path (policy_id,local_path_hash),
  FOREIGN KEY (policy_id) REFERENCES policies(id)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin;
