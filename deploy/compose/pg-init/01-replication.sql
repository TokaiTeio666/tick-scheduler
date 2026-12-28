-- Create the streaming replication role used by deploy/compose replica.
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD 'replicator';
