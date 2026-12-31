-- Add server-side session revocation counter to existing public.accounts tables.
-- Run with the schema owner / migration role before deploying Lares builds that verify session_version.
ALTER TABLE public.accounts
    ADD COLUMN IF NOT EXISTS session_version bigint NOT NULL DEFAULT 0;

GRANT UPDATE (session_version) ON public.accounts TO pantheon;
