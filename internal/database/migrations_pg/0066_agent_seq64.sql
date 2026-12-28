-- 以开机毫秒数起算的序号约 25 天后就会超过 int4，须与 node_agents.last_seq 同宽。
ALTER TABLE agent_boot_marks ALTER COLUMN last_seq TYPE BIGINT;
