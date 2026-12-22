// A sortable column header. A real <button> inside the <th>, so the cell keeps
// its column-header role and announces its sort order.
export function SortHeader<K extends string>(props: {
  k: K
  label: string
  num?: boolean
  dir: 1 | -1 | null // current direction, or null when not sorted by this column
  onSort: (k: K) => void
}) {
  const { k, label, num, dir } = props
  return (
    <th
      className={`sortable${num ? ' num' : ''}${dir ? ' sorted' : ''}`}
      aria-sort={dir === 1 ? 'ascending' : dir === -1 ? 'descending' : undefined}
    >
      <button type="button" className="th-btn" onClick={() => props.onSort(k)}>
        {label}
        {dir && <span aria-hidden>{dir === 1 ? ' ▲' : ' ▼'}</span>}
      </button>
    </th>
  )
}
