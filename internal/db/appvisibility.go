package db

// appVisibleToUserWhere keeps app, project and metrics listings consistent
// across public and shared access, ownership, direct grants and group grants.
//
// It takes THREE placeholders, all bound to the SAME user ID, in order. It
// qualifies its columns with the apps table name so it is valid inside a
// subquery that joins other tables.
const appVisibleToUserWhere = `apps.access = 'public'
	   OR apps.access = 'shared'
	   OR apps.owner_id = ?
	   OR EXISTS (
	       SELECT 1 FROM app_members
	       WHERE app_slug = apps.slug AND user_id = ?
	   )
	   OR EXISTS (
	       SELECT 1 FROM app_group_access aga
	       JOIN user_groups ug ON ug.group_name = aga.group_name
	       WHERE aga.app_slug = apps.slug AND ug.user_id = ?
	   )`
