// generalPatch returns the General settings the user edited, as PATCH fields.
// original and current hold the raw form values { name, description, project }.
// Untouched fields are left out: sending them would revert a change someone
// else saved while this form was open.
export function generalPatch(original, current) {
  const patch = {};
  for (const [field, key] of [['name', 'name'], ['description', 'description'], ['project', 'project_slug']]) {
    const value = current[field].trim();
    if (current[field] !== original[field] && value !== original[field]) patch[key] = value;
  }
  return patch;
}
